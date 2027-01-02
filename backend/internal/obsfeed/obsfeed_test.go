package obsfeed

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sync/atomic"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

var testSectionCounter atomic.Uint64

func testSectionName(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf(`Local\MirrPaneOBS-test-%d-%d`, os.Getpid(), testSectionCounter.Add(1))
}

type testClock struct{ ns int64 }

func (c *testClock) now() int64 { return c.ns }

func newTestPublisher(t *testing.T) (*Publisher, *testClock) {
	t.Helper()
	p, err := NewPublisher(testSectionName(t))
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}
	clock := &testClock{ns: 1_000_000_000_000}
	p.now = clock.now
	t.Cleanup(p.Close)
	return p, clock
}

func openTestConsumer(t *testing.T, p *Publisher, clock *testClock) *Consumer {
	t.Helper()
	c, err := OpenConsumer(p.Name())
	if err != nil {
		t.Fatalf("OpenConsumer: %v", err)
	}
	if clock != nil {
		c.now = clock.now
		c.attach() // re-stamp the heartbeat on the test clock
	}
	t.Cleanup(c.Close)
	return c
}

func TestLayoutOffsets(t *testing.T) {
	var h header
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"Magic", unsafe.Offsetof(h.Magic), 0x000},
		{"Version", unsafe.Offsetof(h.Version), 0x008},
		{"HeaderBytes", unsafe.Offsetof(h.HeaderBytes), 0x00C},
		{"SlotCount", unsafe.Offsetof(h.SlotCount), 0x010},
		{"SlotAlign", unsafe.Offsetof(h.SlotAlign), 0x014},
		{"SlotDataOffset", unsafe.Offsetof(h.SlotDataOffset), 0x018},
		{"SlotStride", unsafe.Offsetof(h.SlotStride), 0x020},
		{"AudioOffset", unsafe.Offsetof(h.AudioOffset), 0x028},
		{"AudioRingBytes", unsafe.Offsetof(h.AudioRingBytes), 0x030},
		{"AudioRate", unsafe.Offsetof(h.AudioRate), 0x034},
		{"AudioChannels", unsafe.Offsetof(h.AudioChannels), 0x038},
		{"AudioFormat", unsafe.Offsetof(h.AudioFormat), 0x03C},
		{"ProducerPID", unsafe.Offsetof(h.ProducerPID), 0x040},
		{"Generation", unsafe.Offsetof(h.Generation), 0x048},
		{"Publish", unsafe.Offsetof(h.Publish), 0x050},
		{"FrameSeq", unsafe.Offsetof(h.FrameSeq), 0x058},
		{"LastPublishNS", unsafe.Offsetof(h.LastPublishNS), 0x060},
		{"HeartbeatNS", unsafe.Offsetof(h.HeartbeatNS), 0x068},
		{"Width", unsafe.Offsetof(h.Width), 0x070},
		{"Height", unsafe.Offsetof(h.Height), 0x074},
		{"Stride", unsafe.Offsetof(h.Stride), 0x078},
		{"PixelFormat", unsafe.Offsetof(h.PixelFormat), 0x07C},
		{"AdapterLUID", unsafe.Offsetof(h.AdapterLUID), 0x080},
		{"Dropped", unsafe.Offsetof(h.Dropped), 0x088},
		{"AudioWrite", unsafe.Offsetof(h.AudioWrite), 0x090},
		{"AudioEpoch", unsafe.Offsetof(h.AudioEpoch), 0x098},
		{"ConsumerPID", unsafe.Offsetof(h.ConsumerPID), 0x0A0},
		{"ConsumerFlags", unsafe.Offsetof(h.ConsumerFlags), 0x0A4},
		{"ConsumerNS", unsafe.Offsetof(h.ConsumerNS), 0x0A8},
		{"ConsumerAdopted", unsafe.Offsetof(h.ConsumerAdopted), 0x0B0},
		{"ConsumerWidth", unsafe.Offsetof(h.ConsumerWidth), 0x0B8},
		{"ConsumerHeight", unsafe.Offsetof(h.ConsumerHeight), 0x0BC},
		{"Reserved1", unsafe.Offsetof(h.Reserved1), 0x0C0},
		{"Reserved1[3]", unsafe.Offsetof(h.Reserved1) + 24, 0x0D8},
		{"Slots", unsafe.Offsetof(h.Slots), 0x100},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("header.%s offset = 0x%X, want 0x%X", c.name, c.got, c.want)
		}
	}
	if got := unsafe.Sizeof(header{}); got != uintptr(HeaderBytes) {
		t.Errorf("sizeof(header) = %d, want %d", got, HeaderBytes)
	}
	var s slotEntry
	if got := unsafe.Sizeof(s); got != 64 {
		t.Errorf("sizeof(slotEntry) = %d, want 64", got)
	}
	slotChecks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"Seq", unsafe.Offsetof(s.Seq), 0x00},
		{"Claim", unsafe.Offsetof(s.Claim), 0x08},
		{"Flags", unsafe.Offsetof(s.Flags), 0x0C},
		{"FrameSeq", unsafe.Offsetof(s.FrameSeq), 0x10},
		{"Width", unsafe.Offsetof(s.Width), 0x18},
		{"Height", unsafe.Offsetof(s.Height), 0x1C},
		{"Stride", unsafe.Offsetof(s.Stride), 0x20},
		{"Format", unsafe.Offsetof(s.Format), 0x24},
		{"WriteNS", unsafe.Offsetof(s.WriteNS), 0x28},
		{"WriterPID", unsafe.Offsetof(s.WriterPID), 0x30},
		{"ReaderPID", unsafe.Offsetof(s.ReaderPID), 0x34},
		{"SharedHandle", unsafe.Offsetof(s.SharedHandle), 0x38},
	}
	for _, c := range slotChecks {
		if c.got != c.want {
			t.Errorf("slotEntry.%s offset = 0x%X, want 0x%X", c.name, c.got, c.want)
		}
	}
	var r audioRecord
	if got := unsafe.Sizeof(r); got != AudioRecordHeader {
		t.Errorf("sizeof(audioRecord) = %d, want %d", got, AudioRecordHeader)
	}
	if Magic != 0x31304D4853424F4D {
		t.Errorf("Magic = %#x", Magic)
	}
	// The magic spells a recognisable tag in memory.
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], Magic)
	if string(buf[:]) != "MOBSHM01" {
		t.Errorf("Magic bytes = %q", buf[:])
	}
	binary.LittleEndian.PutUint32(buf[:4], AudioRecordMagic)
	if string(buf[:4]) != "AUDR" {
		t.Errorf("AudioRecordMagic bytes = %q", buf[:4])
	}
}

func TestPublisherPublishAndConsumerLatest(t *testing.T) {
	p, clock := newTestPublisher(t)
	if p.ConsumerActive() {
		t.Fatal("ConsumerActive with no consumer attached")
	}
	c := openTestConsumer(t, p, clock)
	if !p.ConsumerActive() {
		t.Fatal("ConsumerActive after attach")
	}

	pix := make([]byte, 4*3*4)
	for i := range pix {
		pix[i] = byte(i*7 + 1)
	}
	claim, err := p.Acquire(4, 3)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	copy(claim.Pixels(), pix)
	claim.Commit()

	pic, ok := c.Latest()
	if !ok {
		t.Fatal("Latest returned no picture")
	}
	if pic.Width != 4 || pic.Height != 3 || pic.Stride != 16 || !bytes.Equal(pic.Pixels, pix) {
		t.Fatalf("Latest = %dx%d stride %d, pixels equal %v", pic.Width, pic.Height, pic.Stride, bytes.Equal(pic.Pixels, pix))
	}
	if pic.Seq != 1 {
		t.Fatalf("picture seq = %d, want 1", pic.Seq)
	}
	if st := p.ConsumerStats(); st.Adopted != 1 || st.Width != 4 || st.Height != 3 || st.PID != c.pid || st.WantGPU {
		t.Fatalf("ConsumerStats = %+v", st)
	}
	// The reader stamped its PID on the slot before claiming it, so the
	// producer can tell a live reader from one that died holding the claim.
	if i := int(atomic.LoadUint64(&p.hdr.Publish) & 3); atomic.LoadUint32(&p.hdr.Slots[i].ReaderPID) != c.pid {
		t.Fatalf("slot %d ReaderPID = %d, want %d", i, p.hdr.Slots[i].ReaderPID, c.pid)
	}

	// Latest does not advance without a new picture.
	pic2, ok := c.Latest()
	if !ok || pic2.Seq != 1 {
		t.Fatalf("re-read Latest = seq %d ok %v", pic2.Seq, ok)
	}

	// The next picture lands in a different slot.
	pix2 := make([]byte, 4*3*4)
	for i := range pix2 {
		pix2[i] = 0xAA
	}
	if err := p.Publish(4, 3, 16, pix2); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	pic3, ok := c.Latest()
	if !ok || pic3.Seq != 2 || !bytes.Equal(pic3.Pixels, pix2) {
		t.Fatalf("second Latest = seq %d ok %v", pic3.Seq, ok)
	}

	p.ClearPicture()
	if _, ok := c.Latest(); ok {
		t.Fatal("Latest returned a picture after ClearPicture")
	}
}

func TestPublisherAcquireNoSlotWhenAllHeld(t *testing.T) {
	p, _ := newTestPublisher(t)
	// Held by a live reader (this process): the producer must not take them.
	for i := 0; i < SlotCount; i++ {
		atomic.StoreUint32(&p.hdr.Slots[i].ReaderPID, uint32(os.Getpid()))
		atomic.StoreUint32(&p.hdr.Slots[i].Claim, claimReader)
	}
	if _, err := p.Acquire(4, 4); !errors.Is(err, ErrNoSlot) {
		t.Fatalf("Acquire error = %v, want ErrNoSlot", err)
	}
	if p.hdr.Dropped != 1 {
		t.Fatalf("Dropped = %d, want 1", p.hdr.Dropped)
	}
	for i := 0; i < SlotCount; i++ {
		atomic.StoreUint32(&p.hdr.Slots[i].Claim, claimFree)
	}
	if c, err := p.Acquire(4, 4); err != nil {
		t.Fatalf("Acquire after release: %v", err)
	} else {
		c.Cancel()
	}
}

// deadPID returns a process ID that names no running process.
func deadPID(t *testing.T) uint32 {
	t.Helper()
	for pid := uint32(0xFFFFF000); pid > 0x1000; pid -= 4 {
		if !processAlive(pid) {
			return pid
		}
	}
	t.Fatal("no unused process ID found")
	return 0
}

// A reader that died while holding a slot (a force-killed OBS) leaves the
// claim behind. The producer takes such a slot back once the owner stays dead
// past deadReaderReclaimGrace, so two crashes cannot stop picture publishing
// for good and a transient swap-and-restore race cannot steal a live slot.
func TestPublisherReclaimsDeadReaderClaims(t *testing.T) {
	p, clock := newTestPublisher(t)
	dead := deadPID(t)
	for i := 0; i < 2; i++ {
		atomic.StoreUint32(&p.hdr.Slots[i].ReaderPID, dead)
		atomic.StoreUint32(&p.hdr.Slots[i].Claim, claimReader)
	}
	// First observation records the dead PID without reclaiming immediately.
	if c, err := p.Acquire(4, 4); err != nil {
		t.Fatalf("Acquire with one free slot: %v", err)
	} else {
		c.Cancel()
	}
	// Before the grace window expires, all three slots being held yields ErrNoSlot.
	atomic.StoreUint32(&p.hdr.Slots[2].ReaderPID, dead)
	atomic.StoreUint32(&p.hdr.Slots[2].Claim, claimReader)
	if _, err := p.Acquire(4, 4); !errors.Is(err, ErrNoSlot) {
		t.Fatalf("Acquire before reclaim grace = %v, want ErrNoSlot", err)
	}
	// Once the grace window elapses, dead claims are reclaimed.
	clock.ns += int64(deadReaderReclaimGrace)
	atomic.StoreUint32(&p.hdr.Slots[2].Claim, claimFree)
	for round := 0; round < 6; round++ {
		c, err := p.Acquire(4, 4)
		if err != nil {
			t.Fatalf("Acquire round %d with two dead reader claims: %v", round, err)
		}
		c.Commit()
	}
	for i := range p.hdr.Slots {
		if got := atomic.LoadUint32(&p.hdr.Slots[i].Claim); got == claimReader {
			t.Fatalf("slot %d still holds a dead reader claim after six rounds", i)
		}
	}
	// A single dead claim is taken back in steady state after the grace window,
	// even though another slot is free: reclaim does not wait for the ring to
	// run dry.
	for i := range p.hdr.Slots {
		atomic.StoreUint32(&p.hdr.Slots[i].Claim, claimFree)
	}
	p.ClearPicture()
	atomic.StoreUint32(&p.hdr.Slots[0].ReaderPID, dead)
	atomic.StoreUint32(&p.hdr.Slots[0].Claim, claimReader)
	// First pass starts the grace timer; second pass after grace reclaims slot 0.
	if c, err := p.Acquire(4, 4); err != nil {
		t.Fatalf("Acquire seeding dead-reader timer: %v", err)
	} else {
		c.Cancel()
	}
	clock.ns += int64(deadReaderReclaimGrace)
	c, err := p.Acquire(4, 4)
	if err != nil {
		t.Fatalf("Acquire with one dead reader claim and two free slots: %v", err)
	}
	if c.Index() != 0 {
		t.Fatalf("Acquire picked slot %d, want the dead slot 0 taken back", c.Index())
	}
	c.Commit()
	for i := range p.hdr.Slots {
		if atomic.LoadUint32(&p.hdr.Slots[i].Claim) == claimReader {
			t.Fatalf("slot %d still holds a dead reader claim", i)
		}
	}
	// A slot claimed without an owner PID (the tiny window before the reader
	// stamps it) is never taken back.
	for i := 0; i < SlotCount; i++ {
		atomic.StoreUint32(&p.hdr.Slots[i].ReaderPID, 0)
		atomic.StoreUint32(&p.hdr.Slots[i].Claim, claimReader)
	}
	if _, err := p.Acquire(4, 4); !errors.Is(err, ErrNoSlot) {
		t.Fatalf("Acquire with unowned reader claims = %v, want ErrNoSlot", err)
	}
}

// A Latest that loses the claim race must leave the holder's PID in place:
// overwriting a dead owner's PID with this live reader's would make the
// producer treat the dead claim as live and never take the slot back.
func TestLatestFailedClaimRestoresReaderPID(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	dead := deadPID(t)
	slot := &p.hdr.Slots[0]
	atomic.StoreUint32(&slot.ReaderPID, dead)
	atomic.StoreUint32(&slot.Claim, claimReader)
	atomic.StoreUint64(&p.hdr.Publish, 5<<2|0)
	if _, ok := c.Latest(); ok {
		t.Fatal("Latest adopted a slot held by another reader claim")
	}
	if got := atomic.LoadUint32(&slot.ReaderPID); got != dead {
		t.Fatalf("failed Latest left ReaderPID = %d, want %d", got, dead)
	}
	if got := atomic.LoadUint32(&slot.Claim); got != claimReader {
		t.Fatalf("failed Latest changed Claim to %d", got)
	}
	// With the dead owner intact, the producer takes the slot back after grace.
	p.ClearPicture()
	if claim, err := p.Acquire(4, 4); err != nil {
		t.Fatalf("Acquire seeding dead-reader timer: %v", err)
	} else {
		claim.Cancel()
	}
	clock.ns += int64(deadReaderReclaimGrace)
	claim, err := p.Acquire(4, 4)
	if err != nil {
		t.Fatalf("Acquire after failed Latest: %v", err)
	}
	if claim.Index() != 0 {
		t.Fatalf("Acquire picked slot %d, want the dead slot 0 taken back", claim.Index())
	}
	claim.Cancel()
}

// OpenConsumer rejects sections smaller than the header or smaller than the
// declared slot area instead of crashing on out-of-bounds reads.
func TestOpenConsumerRejectsUndersizedSection(t *testing.T) {
	tinyName := testSectionName(t)
	tinyPtr, err := windows.UTF16PtrFromString(tinyName)
	if err != nil {
		t.Fatal(err)
	}
	tiny, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE, 0, 16, tinyPtr)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(tiny)
	if c, err := OpenConsumer(tinyName); err == nil {
		c.Close()
		t.Fatal("OpenConsumer accepted a 16-byte section")
	}

	truncName := testSectionName(t)
	truncPtr, err := windows.UTF16PtrFromString(truncName)
	if err != nil {
		t.Fatal(err)
	}
	trunc, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE, 0, HeaderBytes, truncPtr)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(trunc)
	base, err := windows.MapViewOfFile(trunc, windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, 0, uintptr(HeaderBytes))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.UnmapViewOfFile(base)
	h := (*header)(unsafe.Add(unsafe.Pointer(nil), base))
	h.Magic = Magic
	h.Version = Version
	h.HeaderBytes = HeaderBytes
	h.SlotCount = SlotCount
	h.SlotAlign = SlotAlign
	h.SlotDataOffset = SlotDataOffset
	h.SlotStride = uint64(SlotStrideFor(SlotCapacityWidth, SlotCapacityHeight))
	h.AudioOffset = AudioOffset
	h.AudioRingBytes = AudioRingBytes
	h.AudioRate = AudioRate
	h.AudioChannels = AudioChannels
	h.AudioFormat = AudioFormatS16LE
	if c, err := OpenConsumer(truncName); err == nil {
		c.Close()
		t.Fatal("OpenConsumer accepted a header-only section")
	}
}

// Corrupt skip records and a read cursor near the end of the ring resync
// cleanly without underflowing or reading past the audio ring.
func TestReadAudioCorruptSkipAndTailCursor(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	ring := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(p.hdr), AudioOffset)), int(AudioRingBytes))
	skip := (*audioRecord)(unsafe.Pointer(&ring[0]))
	*skip = audioRecord{Magic: AudioRecordMagic, Flags: audioRecordFlagSkip}
	atomic.StoreUint64(&p.hdr.AudioWrite, AudioRecordHeader)
	if chunks := c.ReadAudio(); len(chunks) != 0 {
		t.Fatalf("ReadAudio on corrupt skip returned %d chunks, want 0", len(chunks))
	}
	if c.audioReadTotal != AudioRecordHeader {
		t.Fatalf("audioReadTotal = %d, want %d", c.audioReadTotal, AudioRecordHeader)
	}

	c.audioReadPos = uint64(AudioRingBytes) - 16
	c.audioReadTotal = uint64(AudioRingBytes) - 64
	atomic.StoreUint64(&p.hdr.AudioWrite, uint64(AudioRingBytes))
	if chunks := c.ReadAudio(); len(chunks) != 0 {
		t.Fatalf("ReadAudio on tail cursor returned %d chunks, want 0", len(chunks))
	}
	if c.audioReadTotal != uint64(AudioRingBytes) {
		t.Fatalf("tail cursor audioReadTotal = %d, want %d", c.audioReadTotal, AudioRingBytes)
	}
}

// A second receiver must not adopt a section whose recorded producer is still
// running; a section left by an exited receiver is reused.
func TestNewPublisherRefusesLiveProducer(t *testing.T) {
	name := testSectionName(t)
	p1, err := NewPublisher(name)
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}
	defer p1.Close()

	live := os.Getppid()
	if live <= 0 || live == os.Getpid() || !processAlive(uint32(live)) {
		t.Skip("no live parent process to stand in for another receiver")
	}
	atomic.StoreUint32(&p1.hdr.ProducerPID, uint32(live))
	if p2, err := NewPublisher(name); err == nil {
		p2.Close()
		t.Fatal("NewPublisher adopted a section owned by a live producer")
	}

	atomic.StoreUint32(&p1.hdr.ProducerPID, deadPID(t))
	gen := atomic.LoadUint64(&p1.hdr.Generation)
	p2, err := NewPublisher(name)
	if err != nil {
		t.Fatalf("NewPublisher after the producer exited: %v", err)
	}
	defer p2.Close()
	if got := atomic.LoadUint64(&p2.hdr.Generation); got != gen+1 {
		t.Fatalf("Generation = %d, want %d", got, gen+1)
	}
	if got := atomic.LoadUint32(&p2.hdr.ProducerPID); got != uint32(os.Getpid()) {
		t.Fatalf("ProducerPID = %d, want %d", got, os.Getpid())
	}
}

// Close waits for a WriteAudio that is already running and turns later calls
// into no-ops instead of touching the unmapped section.
func TestWriteAudioAfterClose(t *testing.T) {
	p, clock := newTestPublisher(t)
	openTestConsumer(t, p, clock)
	p.Close()
	p.WriteAudio(ramp(480), 48000, 2)
	p.Close()
	if err := p.Publish(4, 4, 16, make([]byte, 64)); err == nil {
		t.Fatal("Publish succeeded after Close")
	}
}

func TestPublisherReuseAcrossReceivers(t *testing.T) {
	name := testSectionName(t)
	p1, err := NewPublisher(name)
	if err != nil {
		t.Fatalf("NewPublisher 1: %v", err)
	}
	clock := &testClock{ns: 5_000_000_000}
	p1.now = clock.now
	if err := p1.Publish(4, 4, 16, make([]byte, 64)); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	gen1 := p1.hdr.Generation
	epoch1 := p1.hdr.AudioEpoch
	c := openTestConsumer(t, p1, clock)
	// The first receiver goes away while the plugin keeps the section mapped.
	p1.Close()

	p2, err := NewPublisher(name)
	if err != nil {
		t.Fatalf("NewPublisher 2: %v", err)
	}
	t.Cleanup(p2.Close)
	p2.now = clock.now
	if p2.hdr.Generation != gen1+1 {
		t.Fatalf("Generation = %d, want %d", p2.hdr.Generation, gen1+1)
	}
	if p2.hdr.AudioEpoch != epoch1+1 {
		t.Fatalf("AudioEpoch = %d, want %d", p2.hdr.AudioEpoch, epoch1+1)
	}
	if p2.hdr.Publish != 0 {
		t.Fatalf("Publish = %#x after reuse, want 0", p2.hdr.Publish)
	}
	if _, ok := c.Latest(); ok {
		t.Fatal("consumer read a picture after the receiver restarted")
	}
	if err := p2.Publish(8, 2, 32, make([]byte, 64)); err != nil {
		t.Fatalf("Publish on reused section: %v", err)
	}
	pic, ok := c.Latest()
	if !ok || pic.Width != 8 || pic.Height != 2 {
		t.Fatalf("Latest after reuse = %dx%d ok %v", pic.Width, pic.Height, ok)
	}
	if pic.Seq <= 1 {
		t.Fatalf("sequence restarted at %d; it must stay monotonic across a receiver restart", pic.Seq)
	}
}

func TestConsumerActiveWindow(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	if !p.ConsumerActive() {
		t.Fatal("not active right after attach")
	}
	clock.ns += int64(ConsumerActiveWindow) - 1
	if !p.ConsumerActive() {
		t.Fatal("inactive inside the window")
	}
	clock.ns += 2
	if p.ConsumerActive() {
		t.Fatal("still active after the window lapsed")
	}
	c.Heartbeat()
	if !p.ConsumerActive() {
		t.Fatal("not active after heartbeat")
	}
	c.Detach()
	if p.ConsumerActive() {
		t.Fatal("active after Detach")
	}
}

func TestVCamActiveWindow(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	c.Detach()
	if p.ConsumerActive() {
		t.Fatal("OBS plugin consumer active after Detach")
	}

	c.AttachVirtualCamera(VCamFlagAttached)
	if !p.VCamActive() {
		t.Fatal("vcam not active after attach")
	}
	if p.ConsumerActive() || p.ConsumerStats().Flags != 0 {
		t.Fatal("vcam attach claimed the OBS plugin consumer words")
	}
	clock.ns += int64(ConsumerActiveWindow) - 1
	if !p.VCamActive() {
		t.Fatal("vcam inactive inside the window")
	}
	clock.ns += 2
	if p.VCamActive() {
		t.Fatal("vcam still active after the window lapsed")
	}
	c.VirtualCameraHeartbeat()
	if !p.VCamActive() {
		t.Fatal("vcam not active after heartbeat")
	}
	// The attached bit is required: a fresh heartbeat alone is not enough.
	c.AttachVirtualCamera(0)
	c.VirtualCameraHeartbeat()
	if p.VCamActive() {
		t.Fatal("vcam active without the attached bit")
	}
	// A different process's detach leaves this camera's words alone.
	atomic.StoreUint64(&p.hdr.Reserved1[1], uint64(VCamFlagAttached)<<32|1)
	c.DetachVirtualCamera()
	if atomic.LoadUint64(&p.hdr.Reserved1[1]) != uint64(VCamFlagAttached)<<32|1 {
		t.Fatal("detach cleared another process's vcam words")
	}
	// This process's detach clears the attached bit.
	c.AttachVirtualCamera(VCamFlagAttached)
	if !p.VCamActive() {
		t.Fatal("vcam not active after re-attach")
	}
	c.DetachVirtualCamera()
	if p.VCamActive() || atomic.LoadUint64(&p.hdr.Reserved1[1]) != 0 {
		t.Fatal("vcam active after DetachVirtualCamera")
	}

	// Several camera instances share the word: another process's detach (or a
	// clear) drops it, and this camera's next heartbeat stamps itself back
	// instead of staying detached forever.
	c.AttachVirtualCamera(VCamFlagAttached)
	atomic.StoreUint64(&p.hdr.Reserved1[1], 0)
	c.VirtualCameraHeartbeat()
	if got, want := atomic.LoadUint64(&p.hdr.Reserved1[1]), uint64(VCamFlagAttached)<<32|uint64(os.Getpid()); got != want {
		t.Fatalf("heartbeat did not restore cleared vcam word: got %#x, want %#x", got, want)
	}
	atomic.StoreUint64(&p.hdr.Reserved1[1], uint64(VCamFlagAttached)<<32|424242)
	c.VirtualCameraHeartbeat()
	if got, want := atomic.LoadUint64(&p.hdr.Reserved1[1]), uint64(VCamFlagAttached)<<32|uint64(os.Getpid()); got != want {
		t.Fatalf("heartbeat did not reclaim vcam word from another instance: got %#x, want %#x", got, want)
	}
	if !p.VCamActive() {
		t.Fatal("vcam inactive after heartbeat reclaimed the word")
	}
	// Detach leaves a foreign instance's word alone (already checked above),
	// and clears this process's own word.
	c.DetachVirtualCamera()
	if atomic.LoadUint64(&p.hdr.Reserved1[1]) != 0 {
		t.Fatal("detach did not clear this process's vcam word")
	}

	// The heartbeat re-stamps the flags the instance attached with: an
	// instance attached without the attached bit must not turn into an active
	// camera after reclaiming a cleared word.
	c.AttachVirtualCamera(0)
	atomic.StoreUint64(&p.hdr.Reserved1[1], 0)
	c.VirtualCameraHeartbeat()
	if got, want := atomic.LoadUint64(&p.hdr.Reserved1[1]), uint64(os.Getpid()); got != want {
		t.Fatalf("heartbeat with flags 0: got %#x, want %#x", got, want)
	}
	if p.VCamActive() {
		t.Fatal("vcam active after flags-0 heartbeat")
	}
	// A heartbeat from a consumer that never attached stamps nothing.
	c.DetachVirtualCamera()
	atomic.StoreUint64(&p.hdr.Reserved1[2], 0)
	c.VirtualCameraHeartbeat()
	if atomic.LoadUint64(&p.hdr.Reserved1[1]) != 0 || atomic.LoadUint64(&p.hdr.Reserved1[2]) != 0 {
		t.Fatal("detached consumer heartbeat stamped the vcam words")
	}
}

// Several camera instances in one process share the attach word: stopping one
// leaves it attached for the others, the last one to detach clears it, and
// Close detaches an attached consumer.
func TestVCamSameProcessInstances(t *testing.T) {
	p, clock := newTestPublisher(t)
	a := openTestConsumer(t, p, clock)
	b := openTestConsumer(t, p, clock)
	a.Detach()
	b.Detach()
	want := uint64(VCamFlagAttached)<<32 | uint64(os.Getpid())

	a.AttachVirtualCamera(VCamFlagAttached)
	b.AttachVirtualCamera(VCamFlagAttached)
	if !p.VCamActive() {
		t.Fatal("vcam not active with two instances attached")
	}
	a.DetachVirtualCamera()
	if got := atomic.LoadUint64(&p.hdr.Reserved1[1]); got != want || !p.VCamActive() {
		t.Fatalf("one instance's detach changed the word while another is attached: got %#x", got)
	}
	b.VirtualCameraHeartbeat()
	if !p.VCamActive() {
		t.Fatal("vcam inactive after the remaining instance's heartbeat")
	}
	b.DetachVirtualCamera()
	if atomic.LoadUint64(&p.hdr.Reserved1[1]) != 0 || p.VCamActive() {
		t.Fatal("last instance's detach left the vcam word attached")
	}

	// Closing an attached consumer detaches it (and only clears the word when
	// it is the last instance).
	a.AttachVirtualCamera(VCamFlagAttached)
	b.AttachVirtualCamera(VCamFlagAttached)
	a.Close()
	if got := atomic.LoadUint64(&p.hdr.Reserved1[1]); got != want {
		t.Fatalf("Close of one instance cleared the word: got %#x", got)
	}
	b.Close()
	if atomic.LoadUint64(&p.hdr.Reserved1[1]) != 0 || p.VCamActive() {
		t.Fatal("Close of the last attached consumer left the vcam word attached")
	}
}

func ramp(n int) []int16 {
	out := make([]int16, n*2)
	for i := range out {
		out[i] = int16(i*37 - 3000)
	}
	return out
}

func pcmOf(t *testing.T, chunk AudioChunk) []int16 {
	t.Helper()
	if len(chunk.PCM)%2 != 0 {
		t.Fatalf("odd PCM length %d", len(chunk.PCM))
	}
	out := make([]int16, len(chunk.PCM)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(chunk.PCM[i*2:]))
	}
	return out
}

func TestWriteAudioRequiresActiveConsumer(t *testing.T) {
	p, clock := newTestPublisher(t)
	p.WriteAudio(ramp(480), 48000, 2)
	if p.hdr.AudioWrite != 0 {
		t.Fatalf("AudioWrite = %d without a consumer, want 0", p.hdr.AudioWrite)
	}
	c := openTestConsumer(t, p, clock)
	p.WriteAudio(ramp(480), 48000, 2)
	if p.hdr.AudioWrite == 0 {
		t.Fatal("AudioWrite = 0 with a consumer attached")
	}
	// Wrong rates and layouts are ignored.
	before := p.hdr.AudioWrite
	p.WriteAudio(ramp(480), 44100, 2)
	p.WriteAudio(ramp(480), 48000, 1)
	if p.hdr.AudioWrite != before {
		t.Fatal("WriteAudio accepted a different rate or channel count")
	}
	c.Heartbeat()
	clock.ns += int64(ConsumerActiveWindow) + 1
	before = p.hdr.AudioWrite
	p.WriteAudio(ramp(480), 48000, 2)
	if p.hdr.AudioWrite != before {
		t.Fatal("WriteAudio wrote audio after the consumer went stale")
	}
}

func TestWriteAudioRoundTripAndTimestamps(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	start := clock.ns

	first := ramp(480) // 10 ms
	p.WriteAudio(first, 48000, 2)
	chunks := c.ReadAudio()
	if len(chunks) != 1 {
		t.Fatalf("ReadAudio returned %d chunks, want 1", len(chunks))
	}
	if chunks[0].Frames != 480 {
		t.Fatalf("chunk frames = %d, want 480", chunks[0].Frames)
	}
	if !bytes.Equal(chunks[0].PCM, func() []byte {
		b := make([]byte, len(first)*2)
		for i, s := range first {
			binary.LittleEndian.PutUint16(b[i*2:], uint16(s))
		}
		return b
	}()) {
		t.Fatal("PCM round trip mismatch")
	}
	// The first chunk ends at the arrival time, so it starts 10 ms earlier.
	if want := uint64(start - 10_000_000); chunks[0].TimestampNS != want {
		t.Fatalf("first timestamp = %d, want %d", chunks[0].TimestampNS, want)
	}

	// A chunk that arrives on time continues the timeline without a jump.
	clock.ns = start + 10_000_000
	second := ramp(240) // 5 ms
	p.WriteAudio(second, 48000, 2)
	chunks = c.ReadAudio()
	if len(chunks) != 1 {
		t.Fatalf("second ReadAudio returned %d chunks, want 1", len(chunks))
	}
	if want := uint64(start); chunks[0].TimestampNS != want {
		t.Fatalf("second timestamp = %d, want %d (continuous)", chunks[0].TimestampNS, want)
	}
	if !bytes.Equal(int16Bytes(pcmOf(t, chunks[0])), int16Bytes(second)) {
		t.Fatal("second chunk PCM mismatch")
	}

	// A gap longer than 100 ms restarts the timeline at the arrival time.
	clock.ns = start + 500_000_000
	third := ramp(96) // 2 ms
	p.WriteAudio(third, 48000, 2)
	chunks = c.ReadAudio()
	if len(chunks) != 1 {
		t.Fatalf("third ReadAudio returned %d chunks, want 1", len(chunks))
	}
	if want := uint64(clock.ns - 2_000_000); chunks[0].TimestampNS != want {
		t.Fatalf("post-gap timestamp = %d, want %d", chunks[0].TimestampNS, want)
	}
}

func TestWriteAudioLargeChunkSplits(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	total := ramp(audioMaxFrames + 100)
	p.WriteAudio(total, 48000, 2)
	chunks := c.ReadAudio()
	if len(chunks) != 2 {
		t.Fatalf("ReadAudio returned %d chunks, want 2", len(chunks))
	}
	if chunks[0].Frames != audioMaxFrames || chunks[1].Frames != 100 {
		t.Fatalf("chunk frames = %d, %d; want %d, 100", chunks[0].Frames, chunks[1].Frames, audioMaxFrames)
	}
	got := append(pcmOf(t, chunks[0]), pcmOf(t, chunks[1])...)
	if !bytes.Equal(int16Bytes(got), int16Bytes(total)) {
		t.Fatal("split chunk PCM mismatch")
	}
	// The second record continues the first one's timeline.
	if want := chunks[0].TimestampNS + uint64(int64(audioMaxFrames)*1_000_000_000/AudioRate); chunks[1].TimestampNS != want {
		t.Fatalf("split timestamp = %d, want %d", chunks[1].TimestampNS, want)
	}
}

func int16Bytes(s []int16) []byte {
	b := make([]byte, len(s)*2)
	for i, v := range s {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(v))
	}
	return b
}

func TestAudioRingWrap(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	// 4096-frame records are 16 KiB; 48 records cross the 256 KiB ring twice
	// and force skip records at the end of the ring.
	const records = 48
	var want []int16
	for i := 0; i < records; i++ {
		samples := ramp(audioMaxFrames)
		for j := range samples {
			samples[j] = int16(j + i)
		}
		p.WriteAudio(samples, 48000, 2)
		clock.ns += int64(audioMaxFrames) * 1_000_000_000 / AudioRate
		c.Heartbeat() // keep the consumer active as the test clock advances
		want = append(want, samples...)
		chunks := c.ReadAudio()
		if len(chunks) != 1 {
			t.Fatalf("record %d: ReadAudio returned %d chunks, want 1", i, len(chunks))
		}
		if !bytes.Equal(int16Bytes(pcmOf(t, chunks[0])), int16Bytes(samples)) {
			t.Fatalf("record %d PCM mismatch across the ring wrap", i)
		}
	}
	if p.audioTotal <= 2*uint64(AudioRingBytes) {
		t.Fatalf("test wrote %d bytes; want more than two ring lengths to exercise wrap and skip records", p.audioTotal)
	}
}

func TestAudioOverrunDropsBacklog(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	// Write more than the ring holds without reading: 24 × 16 KiB = 384 KiB.
	for i := 0; i < 24; i++ {
		p.WriteAudio(ramp(audioMaxFrames), 48000, 2)
	}
	if chunks := c.ReadAudio(); len(chunks) != 0 {
		t.Fatalf("ReadAudio returned %d chunks after an overrun, want 0", len(chunks))
	}
	// The consumer resynchronised at the committed write position and reads
	// the next record cleanly.
	p.WriteAudio(ramp(480), 48000, 2)
	chunks := c.ReadAudio()
	if len(chunks) != 1 || chunks[0].Frames != 480 {
		t.Fatalf("ReadAudio after overrun = %d chunks, frames %v", len(chunks), func() []uint32 {
			var f []uint32
			for _, ch := range chunks {
				f = append(f, ch.Frames)
			}
			return f
		}())
	}

	// Near-overrun: 9 × 16 KiB = 147,744 bytes is less than the ring holds but
	// more than the ring minus the margin, so the producer is about to lap the
	// reader. The backlog is dropped before any record can be overwritten
	// while the reader parses and copies it.
	for i := 0; i < 9; i++ {
		p.WriteAudio(ramp(audioMaxFrames), 48000, 2)
	}
	if chunks := c.ReadAudio(); len(chunks) != 0 {
		t.Fatalf("ReadAudio returned %d chunks with the producer half a ring ahead, want 0", len(chunks))
	}
	p.WriteAudio(ramp(480), 48000, 2)
	if chunks := c.ReadAudio(); len(chunks) != 1 || chunks[0].Frames != 480 {
		t.Fatalf("ReadAudio after near-overrun = %d chunks", len(chunks))
	}
}

func TestAudioEpochReset(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	p.WriteAudio(ramp(480), 48000, 2)
	if chunks := c.ReadAudio(); len(chunks) != 1 {
		t.Fatalf("pre-reset ReadAudio returned %d chunks", len(chunks))
	}
	epoch := p.hdr.AudioEpoch
	p.ResetStream()
	if p.hdr.AudioEpoch != epoch+1 {
		t.Fatalf("AudioEpoch = %d, want %d", p.hdr.AudioEpoch, epoch+1)
	}
	if p.hdr.AudioWrite != 0 || p.hdr.Publish != 0 {
		t.Fatalf("ResetStream left AudioWrite=%d Publish=%#x", p.hdr.AudioWrite, p.hdr.Publish)
	}
	if chunks := c.ReadAudio(); len(chunks) != 0 {
		t.Fatalf("ReadAudio returned %d chunks after ResetStream", len(chunks))
	}
	fresh := ramp(240)
	clock.ns += 200_000_000
	p.WriteAudio(fresh, 48000, 2)
	chunks := c.ReadAudio()
	if len(chunks) != 1 || !bytes.Equal(int16Bytes(pcmOf(t, chunks[0])), int16Bytes(fresh)) {
		t.Fatalf("post-reset ReadAudio returned %d chunks", len(chunks))
	}
}

func TestPublishGPUAndFormats(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	claim, err := p.Acquire(16, 16)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	claim.CommitGPU(0x1234, 0xABCD)
	if p.hdr.PixelFormat != FormatDXGIBGRA || p.hdr.AdapterLUID != 0xABCD {
		t.Fatalf("GPU commit header: format %d luid %#x", p.hdr.PixelFormat, p.hdr.AdapterLUID)
	}
	slot := p.hdr.Slots[claim.Index()]
	if slot.Format != FormatDXGIBGRA || slot.SharedHandle != 0x1234 {
		t.Fatalf("GPU slot: format %d handle %#x", slot.Format, slot.SharedHandle)
	}
	if _, ok := c.Latest(); ok {
		t.Fatal("Go consumer returned a GPU slot as a CPU picture")
	}
}

// An NV12 claim publishes a tightly packed picture (BT.709 studio colour in
// the slot flags); the consumer returns the luma and chroma planes and the
// header and slot metadata describe it.
func TestAcquireNV12CommitAndLatest(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	const w, h = 8, 6
	claim, err := p.AcquireNV12(w, h)
	if err != nil {
		t.Fatalf("AcquireNV12: %v", err)
	}
	if claim.Format() != FormatNV12 || claim.Stride() != w {
		t.Fatalf("claim format=%d stride=%d, want NV12 stride %d", claim.Format(), claim.Stride(), w)
	}
	luma := w * h
	if len(claim.Pixels()) != luma+luma/2 || len(claim.UV()) != luma/2 {
		t.Fatalf("claim buffers: pixels %d, uv %d", len(claim.Pixels()), len(claim.UV()))
	}
	// Commit()/CommitGPU() must not publish an NV12 claim as another format.
	claim.Commit()
	if p.hdr.Publish != 0 {
		t.Fatal("Commit() published an NV12 claim")
	}
	for i := range claim.Pixels() {
		claim.Pixels()[i] = byte(i*3 + 1)
	}
	for i := range claim.UV() {
		claim.UV()[i] = byte(i*5 + 7)
	}
	y := append([]byte(nil), claim.Pixels()[:luma]...)
	uv := append([]byte(nil), claim.UV()...)
	claim.CommitNV12(NV12ColorBT709Studio)

	slot := p.hdr.Slots[claim.Index()]
	if slot.Format != FormatNV12 || slot.Flags != NV12ColorBT709Studio || slot.Stride != w ||
		slot.Width != w || slot.Height != h {
		t.Fatalf("NV12 slot: format %d flags %d stride %d %dx%d", slot.Format, slot.Flags, slot.Stride, slot.Width, slot.Height)
	}
	if p.hdr.PixelFormat != FormatNV12 || p.hdr.Stride != w || p.hdr.Width != w || p.hdr.Height != h {
		t.Fatalf("NV12 header: format %d stride %d %dx%d", p.hdr.PixelFormat, p.hdr.Stride, p.hdr.Width, p.hdr.Height)
	}
	if got := c.hdr.Slots[claim.Index()].SharedHandle; got != 0 {
		t.Fatalf("NV12 slot shared handle = %#x, want 0", got)
	}

	pic, ok := c.Latest()
	if !ok {
		t.Fatal("Latest returned no NV12 picture")
	}
	if pic.Format != FormatNV12 || pic.Color != NV12ColorBT709Studio || pic.Width != w || pic.Height != h || pic.Stride != w {
		t.Fatalf("NV12 picture: format %d color %d %dx%d stride %d", pic.Format, pic.Color, pic.Width, pic.Height, pic.Stride)
	}
	if !bytes.Equal(pic.Pixels, y) || !bytes.Equal(pic.UV, uv) {
		t.Fatal("NV12 planes differ from what was committed")
	}
	if pic.Seq != 1 {
		t.Fatalf("NV12 seq = %d, want 1", pic.Seq)
	}
	// The consumer's copy is detached from the shared slot.
	claim2, err := p.AcquireNV12(w, h)
	if err != nil {
		t.Fatalf("second AcquireNV12: %v", err)
	}
	for i := range claim2.Pixels() {
		claim2.Pixels()[i] = 0xEE
	}
	claim2.CommitNV12(NV12ColorBT709Studio)
	if !bytes.Equal(pic.Pixels, y) || !bytes.Equal(pic.UV, uv) {
		t.Fatal("consumer's NV12 picture changed with the next publish")
	}

	// Odd dimensions, pictures past the slot capacity and oversized pictures
	// are refused before a slot is taken.
	for _, dim := range [][2]int{{0, 4}, {4, 0}, {3, 4}, {4, 3}, {4096, 2306}, {4098, 2}} {
		if cl, err := p.AcquireNV12(dim[0], dim[1]); err == nil {
			cl.Cancel()
			t.Fatalf("AcquireNV12(%d,%d) succeeded, want error", dim[0], dim[1])
		}
	}
	if cl, err := p.AcquireNV12(4096, 2304); err != nil {
		t.Fatalf("AcquireNV12(4096,2304): %v", err)
	} else {
		cl.Cancel()
	}
}

// Latest refuses an NV12 slot whose metadata is inconsistent instead of
// reading past the slot or handing out garbage: wrong stride, odd size, wrong
// colour flags, or a payload larger than the slot.
func TestNV12LatestRejectsInvalidSlots(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	claim, err := p.AcquireNV12(8, 6)
	if err != nil {
		t.Fatalf("AcquireNV12: %v", err)
	}
	claim.CommitNV12(NV12ColorBT709Studio)
	slot := &p.hdr.Slots[claim.Index()]
	if _, ok := c.Latest(); !ok {
		t.Fatal("valid NV12 picture rejected")
	}
	cases := []struct {
		name  string
		patch func(s *slotEntry)
	}{
		{"stride", func(s *slotEntry) { s.Stride = 16 }},
		{"odd width", func(s *slotEntry) { s.Width = 7 }},
		{"odd height", func(s *slotEntry) { s.Height = 5 }},
		{"tiny", func(s *slotEntry) { s.Width = 0 }},
		{"colour", func(s *slotEntry) { s.Flags = 0 }},
		{"colour unknown", func(s *slotEntry) { s.Flags = 2 }},
		{"too large", func(s *slotEntry) { s.Width = 8192; s.Height = 4096; s.Stride = 8192 }},
		{"overflowing dims", func(s *slotEntry) { s.Width = 0xAAAB5496; s.Height = 0xFFFF0120; s.Stride = 0xAAAB5496 }},
	}
	for _, tc := range cases {
		saved := *slot
		tc.patch(slot)
		if _, ok := c.Latest(); ok {
			t.Errorf("%s: Latest accepted an invalid NV12 slot", tc.name)
		}
		if atomic.LoadUint32(&slot.Claim) != claimFree {
			t.Errorf("%s: rejected NV12 slot left claimed", tc.name)
		}
		*slot = saved
	}
	if _, ok := c.Latest(); !ok {
		t.Fatal("valid NV12 picture rejected after restoring the slot")
	}
}

// The virtual camera request word (Reserved1[3]) decodes only complete,
// in-range requests; anything else leaves the producer on the RGBA path.
func TestVCamRequestWord(t *testing.T) {
	p, _ := newTestPublisher(t)
	if _, ok := p.VCamRequest(); ok {
		t.Fatal("zero request word reported as a request")
	}
	const pid = 0x1234
	// The request is only honoured while the attach word carries the same pid.
	atomic.StoreUint64(&p.hdr.Reserved1[1], uint64(VCamFlagAttached)<<32|pid)
	word := EncodeVCamRequest(1920, 1080, VCamFormatNV12, pid)
	if want := uint64(1920) | uint64(1080)<<16 | uint64(1)<<40 | uint64(pid)<<48; word != want {
		t.Fatalf("EncodeVCamRequest(1920,1080,NV12,0x%x) = %#x, want %#x", pid, word, want)
	}
	if want := uint64(64) | uint64(36)<<16 | uint64(VCamFormatRGB24)<<32 | uint64(1)<<40 | uint64(0xABCD)<<48; EncodeVCamRequest(64, 36, VCamFormatRGB24, 0xABCD) != want {
		t.Fatalf("EncodeVCamRequest(64,36,RGB24) = %#x, want %#x", EncodeVCamRequest(64, 36, VCamFormatRGB24, 0xABCD), want)
	}
	for _, f := range []int{VCamFormatNV12, VCamFormatYUY2, VCamFormatRGB24} {
		atomic.StoreUint64(&p.hdr.Reserved1[VCamRequestWord], EncodeVCamRequest(1280, 720, f, pid))
		req, ok := p.VCamRequest()
		if !ok || req.Width != 1280 || req.Height != 720 || req.Format != f {
			t.Fatalf("VCamRequest format %d = %+v ok=%v", f, req, ok)
		}
	}
	// A request stamped by another process (a crashed camera's leftover) is
	// ignored while this process holds the attach word.
	atomic.StoreUint64(&p.hdr.Reserved1[VCamRequestWord], EncodeVCamRequest(1280, 720, VCamFormatNV12, pid+1))
	if req, ok := p.VCamRequest(); ok {
		t.Fatalf("VCamRequest accepted a request from another pid: %+v", req)
	}
	bad := []struct {
		name string
		word uint64
	}{
		{"version 0", uint64(64) | uint64(36)<<16 | uint64(VCamFormatNV12)<<32 | uint64(pid)<<48},
		{"version 2", uint64(64) | uint64(36)<<16 | uint64(2)<<40 | uint64(pid)<<48},
		{"odd width", EncodeVCamRequest(63, 36, VCamFormatNV12, pid)},
		{"odd height", EncodeVCamRequest(64, 35, VCamFormatNV12, pid)},
		{"zero", EncodeVCamRequest(0, 36, VCamFormatNV12, pid)},
		{"too wide", EncodeVCamRequest(4098, 36, VCamFormatNV12, pid)},
		{"too tall", EncodeVCamRequest(64, 2306, VCamFormatNV12, pid)},
		{"format 3", EncodeVCamRequest(64, 36, 3, pid)},
		{"format 15", EncodeVCamRequest(64, 36, 15, pid)},
	}
	for _, tc := range bad {
		atomic.StoreUint64(&p.hdr.Reserved1[VCamRequestWord], tc.word)
		if req, ok := p.VCamRequest(); ok {
			t.Errorf("%s: VCamRequest accepted %+v (word %#x)", tc.name, req, tc.word)
		}
	}
	// A valid request is ignored by VCamActive: the camera must also hold the
	// attach word and a fresh heartbeat.
	atomic.StoreUint64(&p.hdr.Reserved1[1], 0)
	atomic.StoreUint64(&p.hdr.Reserved1[VCamRequestWord], EncodeVCamRequest(1280, 720, VCamFormatNV12, pid))
	if p.VCamActive() {
		t.Fatal("request word alone made the camera active")
	}
}

// The reference consumer stamps and re-stamps the request word like the C
// filter: set once, restored by a heartbeat after another instance replaced
// it, and cleared when the last instance detaches.
func TestVCamRequestStampRestoreClear(t *testing.T) {
	p, clock := newTestPublisher(t)
	a := openTestConsumer(t, p, clock)
	b := openTestConsumer(t, p, clock)
	a.Detach()
	b.Detach()
	a.AttachVirtualCamera(VCamFlagAttached)
	a.SetVirtualCameraRequest(1920, 1080, VCamFormatNV12)
	req, ok := p.VCamRequest()
	if !ok || req.Width != 1920 || req.Height != 1080 || req.Format != VCamFormatNV12 {
		t.Fatalf("VCamRequest = %+v ok=%v", req, ok)
	}
	// Another instance replaces the word; this instance's heartbeat restores it.
	atomic.StoreUint64(&p.hdr.Reserved1[VCamRequestWord], EncodeVCamRequest(640, 480, VCamFormatYUY2, int(a.pid)))
	a.VirtualCameraHeartbeat()
	if req, ok := p.VCamRequest(); !ok || req.Width != 1920 || req.Format != VCamFormatNV12 {
		t.Fatalf("heartbeat did not restore the request: %+v ok=%v", req, ok)
	}
	// A request stamped by another process is ignored until the heartbeat
	// restores this process's word.
	atomic.StoreUint64(&p.hdr.Reserved1[VCamRequestWord], EncodeVCamRequest(640, 480, VCamFormatNV12, int(a.pid)+1))
	if req, ok := p.VCamRequest(); ok {
		t.Fatalf("request from another pid accepted: %+v", req)
	}
	a.VirtualCameraHeartbeat()
	if req, ok := p.VCamRequest(); !ok || req.Width != 1920 {
		t.Fatalf("heartbeat did not restore the request after a foreign pid: %+v ok=%v", req, ok)
	}
	// A second instance shares the process: the first detaching leaves both
	// the attach word and the request in place.
	b.AttachVirtualCamera(VCamFlagAttached)
	a.DetachVirtualCamera()
	if atomic.LoadUint64(&p.hdr.Reserved1[VCamRequestWord]) == 0 {
		t.Fatal("one instance's detach cleared the request while another is attached")
	}
	b.DetachVirtualCamera()
	if got := atomic.LoadUint64(&p.hdr.Reserved1[VCamRequestWord]); got != 0 {
		t.Fatalf("last detach left request word %#x", got)
	}
	if _, ok := p.VCamRequest(); ok {
		t.Fatal("request still reported after detach")
	}
}

// FitRect mirrors vircam_fit_rect in virtual-camera/src/vircam_format.cpp; the// vectors are the ones virtual-camera/test/test_vircam.cpp checks.
func TestFitRect(t *testing.T) {
	cases := []struct {
		sw, sh, dw, dh int
		want           Rect
	}{
		{1920, 1080, 1920, 1080, Rect{0, 0, 1920, 1080}},
		{1920, 1080, 1280, 720, Rect{0, 0, 1280, 720}},
		{1080, 2400, 1920, 1080, Rect{716, 0, 486, 1080}},
		{640, 480, 1280, 720, Rect{160, 0, 960, 720}},
		{1920, 1080, 640, 480, Rect{0, 60, 640, 360}},
		{4, 4, 64, 36, Rect{14, 0, 36, 36}},
		{4, 2, 8, 8, Rect{0, 2, 8, 4}},
		{320, 240, 1920, 1080, Rect{240, 0, 1440, 1080}},
		{0, 240, 64, 36, Rect{0, 0, 64, 36}},
		{320, 240, 0, 36, Rect{0, 0, 0, 36}},
	}
	for _, c := range cases {
		got := FitRect(c.sw, c.sh, c.dw, c.dh)
		if got != c.want {
			t.Errorf("FitRect(%d,%d -> %d,%d) = %+v, want %+v", c.sw, c.sh, c.dw, c.dh, got, c.want)
		}
	}
}

// The production section names match what the C plugin and the DirectShow
// filter open; the two sections are distinct.
func TestSectionNames(t *testing.T) {
	if DefaultName != `Local\MirrPaneOBS` || VCamName != `Local\MirrPaneVCam` {
		t.Fatalf("section names = %q / %q, want Local\\MirrPaneOBS / Local\\MirrPaneVCam", DefaultName, VCamName)
	}
}

// OpenConsumer accepts only the two known slot strides: the OBS section's
// RGBA stride and the dedicated section's NV12 stride. Any other stride in the
// header is refused instead of mapping slots at the wrong offsets.
func TestOpenConsumerSlotStrideValidation(t *testing.T) {
	name := fmt.Sprintf(`Local\MirrPaneOBS-badstride-%d-%d`, os.Getpid(), testSectionCounter.Add(1))
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatalf("UTF16PtrFromString: %v", err)
	}
	const badStride = 0x10000
	size := uint64(SlotDataOffset) + uint64(SlotCount)*badStride
	mapping, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE,
		uint32(size>>32), uint32(size), namePtr)
	if err != nil {
		t.Skipf("shared memory unavailable: %v", err)
	}
	defer windows.CloseHandle(mapping)
	base, err := windows.MapViewOfFile(mapping, windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, 0, 0)
	if err != nil {
		t.Fatalf("MapViewOfFile: %v", err)
	}
	defer windows.UnmapViewOfFile(base)
	h := (*header)(unsafe.Add(unsafe.Pointer(nil), base))
	h.Magic = Magic
	h.Version = Version
	h.HeaderBytes = HeaderBytes
	h.SlotCount = SlotCount
	h.SlotAlign = SlotAlign
	h.SlotDataOffset = SlotDataOffset
	h.SlotStride = badStride
	h.AudioOffset = AudioOffset
	h.AudioRingBytes = AudioRingBytes
	h.AudioRate = AudioRate
	h.AudioChannels = AudioChannels
	h.AudioFormat = AudioFormatS16LE
	if c, err := OpenConsumer(name); err == nil {
		c.Close()
		t.Fatal("OpenConsumer accepted a section with an unknown slot stride")
	}
	for _, s := range []uint64{uint64(SlotStrideFor(SlotCapacityWidth, SlotCapacityHeight)), VCamSlotStride} {
		validName := fmt.Sprintf(`Local\MirrPaneOBS-goodstride-%d-%d`, os.Getpid(), testSectionCounter.Add(1))
		validNamePtr, err := windows.UTF16PtrFromString(validName)
		if err != nil {
			t.Fatalf("UTF16PtrFromString: %v", err)
		}
		validSize := uint64(SlotDataOffset) + uint64(SlotCount)*s
		vm, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE,
			uint32(validSize>>32), uint32(validSize), validNamePtr)
		if err != nil {
			t.Skipf("shared memory unavailable for stride %#x: %v", s, err)
		}
		vb, err := windows.MapViewOfFile(vm, windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, 0, 0)
		if err != nil {
			_ = windows.CloseHandle(vm)
			t.Fatalf("MapViewOfFile stride %#x: %v", s, err)
		}
		vh := (*header)(unsafe.Add(unsafe.Pointer(nil), vb))
		*vh = *h
		vh.SlotStride = s
		c, err := OpenConsumer(validName)
		_ = windows.UnmapViewOfFile(vb)
		_ = windows.CloseHandle(vm)
		if err != nil {
			t.Fatalf("OpenConsumer with stride %#x: %v", s, err)
		}
		c.Close()
	}
}

// Latest rejects a publish whose slot was rewritten after the publish word was
// read (its frame_seq names a newer picture), and RGBA slots whose stride is
// padded instead of tightly packed; neither leaves the slot claimed.
func TestLatestRejectsStalePublishAndPaddedRGBAStride(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	claim, err := p.Acquire(4, 3)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	for i := range claim.Pixels() {
		claim.Pixels()[i] = byte(i + 1)
	}
	claim.Commit()
	slot := &p.hdr.Slots[claim.Index()]
	seq := atomic.LoadUint64(&p.hdr.Publish) >> 2

	// The producer rewrote and republished the slot between reading the
	// publish word and winning the claim: the frame_seq no longer matches.
	atomic.StoreUint64(&slot.FrameSeq, seq+1)
	if _, ok := c.Latest(); ok {
		t.Fatal("Latest accepted a stale publish (slot rewritten)")
	}
	if got := atomic.LoadUint32(&slot.Claim); got != claimFree {
		t.Fatalf("stale publish left slot claim = %d, want free", got)
	}
	atomic.StoreUint64(&slot.FrameSeq, seq)

	// Rows are published tightly packed; a padded stride passes the old
	// minimum-width check but is not the format's layout.
	atomic.StoreUint32(&slot.Stride, 4*3*4)
	if _, ok := c.Latest(); ok {
		t.Fatal("Latest accepted a padded RGBA stride")
	}
	if got := atomic.LoadUint32(&slot.Claim); got != claimFree {
		t.Fatalf("padded stride left slot claim = %d, want free", got)
	}
	atomic.StoreUint32(&slot.Stride, 4*4)
	pic, ok := c.Latest()
	if !ok || pic.Width != 4 || pic.Height != 3 || pic.Stride != 16 || pic.Seq != seq {
		t.Fatalf("valid RGBA picture after restoring stride: ok=%v %dx%d stride=%d seq=%d", ok, pic.Width, pic.Height, pic.Stride, pic.Seq)
	}
}

// The dedicated virtual-camera section uses the OBS protocol (same magic and
// version) with NV12-sized slots: a full-capacity NV12 picture fits exactly,
// RGBA shares the same byte budget, and its camera words are independent of
// the OBS section's consumer words.
func TestVCamSection(t *testing.T) {
	if VCamSlotStride != 0xD80000 || VCamMappingSize() != 0x28D0000 {
		t.Fatalf("VCamSlotStride=%#x VCamMappingSize=%#x, want 0xd80000 / 0x28d0000", VCamSlotStride, VCamMappingSize())
	}
	name := fmt.Sprintf(`Local\MirrPaneVCam-test-%d-%d`, os.Getpid(), testSectionCounter.Add(1))
	p, err := NewVCamPublisher(name)
	if err != nil {
		t.Fatalf("NewVCamPublisher: %v", err)
	}
	t.Cleanup(p.Close)
	if p.SlotStride() != uint32(VCamSlotStride) {
		t.Fatalf("SlotStride = %#x, want %#x", p.SlotStride(), VCamSlotStride)
	}
	if p.hdr.Magic != Magic || p.hdr.Version != Version || p.hdr.SlotCount != SlotCount {
		t.Fatalf("vcam header = magic %#x version %d slots %d", p.hdr.Magic, p.hdr.Version, p.hdr.SlotCount)
	}

	c, err := OpenConsumer(name)
	if err != nil {
		t.Fatalf("OpenConsumer: %v", err)
	}
	t.Cleanup(c.Close)

	// A full-capacity NV12 picture fills the dedicated slot exactly.
	claim, err := p.AcquireNV12(SlotCapacityWidth, SlotCapacityHeight)
	if err != nil {
		t.Fatalf("AcquireNV12 full capacity: %v", err)
	}
	if got, want := len(claim.Pixels()), int(VCamSlotStride); got != want {
		t.Fatalf("full-capacity NV12 claim = %d bytes, want %d", got, want)
	}
	for i := range claim.Pixels() {
		claim.Pixels()[i] = byte(i * 7)
	}
	claim.CommitNV12(NV12ColorBT709Studio)
	pic, ok := c.Latest()
	if !ok || pic.Format != FormatNV12 || pic.Color != NV12ColorBT709Studio ||
		pic.Width != SlotCapacityWidth || pic.Height != SlotCapacityHeight || pic.Stride != SlotCapacityWidth ||
		len(pic.Pixels) != SlotCapacityWidth*SlotCapacityHeight || len(pic.UV) != SlotCapacityWidth*SlotCapacityHeight/2 {
		t.Fatalf("Latest full-capacity NV12: ok=%v format=%d color=%d %dx%d stride=%d (%d+%d bytes)",
			ok, pic.Format, pic.Color, pic.Width, pic.Height, pic.Stride, len(pic.Pixels), len(pic.UV))
	}
	if pic.Pixels[0] != 0 || pic.Pixels[1] != 7 || pic.UV[len(pic.UV)-1] != byte((14_155_775*7)&0xff) {
		t.Fatalf("copied NV12 payload mismatch: %d %d ... %d", pic.Pixels[0], pic.Pixels[1], pic.UV[len(pic.UV)-1])
	}

	// RGBA shares the byte budget: 1080p fits, 2560x1440 (14,745,600 bytes)
	// is past the 0xD80000 slot and refused.
	rgba, err := p.Acquire(1920, 1080)
	if err != nil {
		t.Fatalf("Acquire 1080p RGBA in vcam section: %v", err)
	}
	rgba.Cancel()
	if _, err := p.Acquire(2560, 1440); err == nil {
		t.Fatal("Acquire accepted a 2560x1440 RGBA picture past the vcam slot budget")
	}

	// The camera words live in the dedicated section only: an OBS publisher
	// beside it reports neither a camera nor its request.
	obs, _ := newTestPublisher(t)
	c.AttachVirtualCamera(VCamFlagAttached)
	t.Cleanup(c.DetachVirtualCamera)
	c.SetVirtualCameraRequest(1280, 720, VCamFormatNV12)
	if !p.VCamActive() {
		t.Fatal("dedicated VCamActive is false after AttachVirtualCamera")
	}
	if req, ok := p.VCamRequest(); !ok || req.Width != 1280 || req.Height != 720 || req.Format != VCamFormatNV12 {
		t.Fatalf("dedicated VCamRequest = %+v ok=%v", req, ok)
	}
	if obs.VCamActive() {
		t.Fatal("OBS publisher reports the dedicated camera attached")
	}
	if _, ok := obs.VCamRequest(); ok {
		t.Fatal("OBS publisher reports the dedicated camera's request")
	}
}

// TestAudioRingTailTooShortForSkipRecord writes blocks of uneven length, down
// to a few frames. Records then end at any multiple of eight bytes, including
// closer to the end of the ring than a skip record is long, and no frame may
// be lost there.
func TestAudioRingTailTooShortForSkipRecord(t *testing.T) {
	p, clock := newTestPublisher(t)
	c := openTestConsumer(t, p, clock)
	rng := rand.New(rand.NewPCG(1, 2))
	var seq int16
	for i := 0; p.audioTotal < 200*uint64(AudioRingBytes); i++ {
		n := 1 + rng.IntN(600)
		if i%2 == 0 {
			n = 1 + rng.IntN(12)
		}
		samples := make([]int16, n*AudioChannels)
		for j := range samples {
			samples[j] = seq
			seq++
		}
		p.WriteAudio(samples, AudioRate, AudioChannels)
		clock.ns += int64(n) * 1_000_000_000 / AudioRate
		c.Heartbeat()
		var got []int16
		for _, chunk := range c.ReadAudio() {
			got = append(got, pcmOf(t, chunk)...)
		}
		if !bytes.Equal(int16Bytes(got), int16Bytes(samples)) {
			t.Fatalf("write %d: read %d of %d frames back", i, len(got)/AudioChannels, n)
		}
	}
}
