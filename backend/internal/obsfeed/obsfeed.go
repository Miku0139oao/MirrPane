// Package obsfeed publishes decoded pictures and PCM audio for the MirrPane
// OBS plugin through a fixed-name shared-memory section.
//
// The plugin (obs-plugin/, built against OBS's libobs) is a synchronous OBS
// source: it renders whatever picture the section announces in video_render and
// outputs the section's audio through obs_source_output_audio. Nothing is
// encoded, probed or sent over a socket on this path.
//
// Layout: a 4 KiB control page, a 256 KiB audio ring at 0x1000, and three
// 64 KiB-aligned picture slots starting at 0x50000. The picture protocol is the
// same claim/publish scheme as internal/frames: a slot is claimed with a
// compare-and-swap before it is written and released only after the pixels are
// in place, and the publish word names the newest slot so a reader never sees a
// half-written picture. Publishing is latest-picture-wins.
//
// The section exists for the lifetime of the receiver process. The plugin
// attaches by opening it and stamping ConsumerFlags/ConsumerNS; the producer
// only publishes pictures and audio while ConsumerActive reports a consumer
// that recently rendered (the plugin stamps ConsumerNS in video_render), so an
// OBS that is not showing the source costs nothing. A restarted receiver reuses
// the same section and bumps Generation; the plugin resets its read state when
// it sees the new generation. A receiver that is still alive owns the section:
// a second receiver gets an error instead of hijacking it. Readers stamp their
// PID on a slot before claiming it, so the producer can take back a claim left
// by a process that died holding it.
//
// The C reader in obs-plugin/mirrpane_shm.c mirrors this file's offsets and
// rules; both sides carry static layout checks and share the tests' protocol
// expectations.
//
// The receiver creates a second section under VCamName for the DirectShow
// virtual camera. It uses the same header, slot and word layout (same magic
// and version), but its slots are sized for the tightly packed NV12 picture of
// the full capacity instead of RGBA and no audio is written into it. The
// camera reads the NV12 picture it requested (or, when no valid request is
// stamped, the source-size NV12 picture and, failing that, an RGBA picture
// that fits the slot budget) from that section, so the OBS section stays
// independent and the OBS plugin keeps its GPU zero-copy path while a camera
// is attached.
package obsfeed

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DefaultName is the section the receiver creates and the OBS plugin opens.
const DefaultName = `Local\MirrPaneOBS`

// VCamName is the section the receiver creates for the DirectShow virtual
// camera. Same control page and slot protocol as DefaultName, but each slot's
// byte budget is the tightly packed NV12 picture of the full capacity
// (VCamSlotStride) and no audio is written to it. It is created alongside the
// OBS section; a filter opens it when a live receiver owns it, and while it is
// absent (or left by a dead receiver) the camera falls back to the legacy
// words and pictures on the OBS section.
const VCamName = `Local\MirrPaneVCam`

// Magic identifies the mapping, so a consumer can reject a foreign section.
const Magic uint64 = 0x31304D4853424F4D // "MOBSHM01" little endian

// Version is bumped when the layout changes incompatibly.
const Version uint32 = 1

// Layout constants.
const (
	HeaderBytes    uint32 = 0x1000
	SlotCount             = 3
	SlotAlign      uint32 = 0x10000
	AudioOffset    uint64 = 0x1000
	AudioRingBytes uint32 = 0x40000
	SlotDataOffset uint64 = 0x50000

	// SlotCapacity is the largest picture a slot accepts, independent of the
	// mirroring size: the iPhone sends 498x1080 upright and 1920x884 sideways,
	// an iPad more. The section is pagefile-backed, so unused capacity costs
	// address space, not memory.
	SlotCapacityWidth  = 4096
	SlotCapacityHeight = 2304

	// VCamSlotStride is the byte budget of one slot in the VCamName section:
	// the tightly packed NV12 picture of the full SlotCapacityWidth x
	// SlotCapacityHeight capacity, rounded up to SlotAlign.
	VCamSlotStride = uint64((SlotCapacityWidth*SlotCapacityHeight*3/2+int(SlotAlign)-1)/int(SlotAlign)) * uint64(SlotAlign)
)

// Picture formats carried by a slot.
const (
	FormatRGBA     uint32 = 1
	FormatDXGIBGRA uint32 = 2 // reserved for a GPU zero-copy picture (SharedHandle)
	// FormatNV12 is a tightly packed NV12 picture produced at the virtual
	// camera's requested output size (already scaled and letterboxed): the
	// luma plane holds width*height bytes (row stride width) followed by the
	// interleaved CbCr plane, width*height/2 bytes (row stride width). Width
	// and height are even and the slot's Flags word carries the colour
	// (NV12ColorBT709Studio). Added without a protocol version bump: readers
	// that only know RGBA/DXGI ignore the slot, and the producer only uses it
	// while the virtual camera asks for it.
	FormatNV12 uint32 = 3
)

// NV12ColorBT709Studio is the slot Flags value of a FormatNV12 picture: BT.709
// matrix with studio (video) range, the conversion the virtual camera's
// vircam_format.cpp produces and expects. Other values are refused.
const NV12ColorBT709Studio uint32 = 1

// Virtual camera request word (Reserved1[3]). The DirectShow filter stamps the
// output format it negotiated so the producer can pre-scale a picture for it;
// a filter or producer that does not know the word leaves it zero and both
// sides fall back to the CPU RGBA picture.
//
//	bits  0..15  width  (even, 2..4096)
//	bits 16..31  height (even, 2..2304)
//	bits 32..35  format (0 NV12, 1 YUY2, 2 RGB24)
//	bits 40..47  request version (1); 0 means no request
//	bits 48..63  low 16 bits of the requesting process's pid; a request is
//	             only honoured while the attach word carries the same pid,
//	             so a request left by a crashed camera is ignored
const (
	VCamRequestWord    = 3
	vcamRequestVersion = 1
	VCamFormatNV12     = 0
	VCamFormatYUY2     = 1
	VCamFormatRGB24    = 2
)

// VCamRequest is the picture the virtual camera asked the producer to build.
type VCamRequest struct {
	Width, Height int
	Format        int
}

// EncodeVCamRequest builds the Reserved1[3] word the DirectShow filter stamps
// for the process pid.
func EncodeVCamRequest(width, height, format, pid int) uint64 {
	return uint64(width&0xFFFF) | uint64(height&0xFFFF)<<16 |
		uint64(format&0xF)<<32 | uint64(vcamRequestVersion)<<40 | uint64(pid&0xFFFF)<<48
}

// Audio ring constants: 48 kHz stereo signed 16-bit little-endian PCM in
// self-describing records.
const (
	AudioRate                  = 48000
	AudioChannels              = 2
	AudioFormatS16LE    uint32 = 1
	AudioRecordMagic    uint32 = 0x52445541 // "AUDR" little endian
	AudioRecordHeader          = 32
	audioRecordFlagSkip        = 1 << 0
	audioMaxFrames             = 4096
	audioGapNS                 = int64(100 * time.Millisecond)
	// audioOverrunMargin is how close the producer may get to lapping the
	// reader before the reader drops the backlog: with half a ring of margin
	// the producer is never writing the bytes the reader parses and copies.
	audioOverrunMargin = AudioRingBytes / 2
)

// Consumer flags stamped into header.ConsumerFlags by the plugin.
const (
	ConsumerFlagAttached uint32 = 1 << 0
	ConsumerFlagWantGPU  uint32 = 1 << 1
)

// VCamFlagAttached is the attached bit of the virtual camera flags packed into
// the high 32 bits of Reserved1[1].
const VCamFlagAttached uint32 = 1 << 0

// ConsumerActiveWindow is how long a plugin heartbeat keeps the consumer
// active. The plugin stamps it on every video_render, so an OBS that is not
// rendering the source lets it lapse within this window.
const ConsumerActiveWindow = 2 * time.Second

// deadReaderReclaimGrace is how long a dead ReaderPID must remain unchanged on
// a claimed slot before the producer reclaims it. This keeps a transient
// swap-and-restore race between concurrent readers from causing a live reader's
// slot to be stolen if one of the contending readers dies mid-attempt.
const deadReaderReclaimGrace = 100 * time.Millisecond

// ErrNoSlot means every slot is currently held, so the picture was dropped.
var ErrNoSlot = errors.New("obsfeed: no free slot")

// Claim states for a slot.
const (
	claimFree   uint32 = 0
	claimWriter uint32 = 1
	claimReader uint32 = 2
)

// slotEntry is the per-slot control block, exactly 64 bytes.
type slotEntry struct {
	Seq          uint64 // 0x00
	Claim        uint32 // 0x08
	Flags        uint32 // 0x0C
	FrameSeq     uint64 // 0x10
	Width        uint32 // 0x18
	Height       uint32 // 0x1C
	Stride       uint32 // 0x20
	Format       uint32 // 0x24
	WriteNS      uint64 // 0x28
	WriterPID    uint32 // 0x30
	ReaderPID    uint32 // 0x34 (stamped by the reader before its claim CAS)
	SharedHandle uint64 // 0x38
}

// header is the 4 KiB control page.
type header struct {
	Magic           uint64                    // 0x000
	Version         uint32                    // 0x008
	HeaderBytes     uint32                    // 0x00C
	SlotCount       uint32                    // 0x010
	SlotAlign       uint32                    // 0x014
	SlotDataOffset  uint64                    // 0x018
	SlotStride      uint64                    // 0x020
	AudioOffset     uint64                    // 0x028
	AudioRingBytes  uint32                    // 0x030
	AudioRate       uint32                    // 0x034
	AudioChannels   uint32                    // 0x038
	AudioFormat     uint32                    // 0x03C
	ProducerPID     uint32                    // 0x040
	Flags           uint32                    // 0x044
	Generation      uint64                    // 0x048
	Publish         uint64                    // 0x050 (seq<<2 | slot index; 0 = no picture)
	FrameSeq        uint64                    // 0x058
	LastPublishNS   uint64                    // 0x060
	HeartbeatNS     uint64                    // 0x068 (producer liveness)
	Width           uint32                    // 0x070
	Height          uint32                    // 0x074
	Stride          uint32                    // 0x078
	PixelFormat     uint32                    // 0x07C
	AdapterLUID     uint64                    // 0x080
	Dropped         uint64                    // 0x088
	AudioWrite      uint64                    // 0x090 (bytes committed to the ring since AudioEpoch)
	AudioEpoch      uint32                    // 0x098
	Reserved0       uint32                    // 0x09C
	ConsumerPID     uint32                    // 0x0A0
	ConsumerFlags   uint32                    // 0x0A4
	ConsumerNS      uint64                    // 0x0A8 (plugin heartbeat, same clock as os_gettime_ns)
	ConsumerAdopted uint64                    // 0x0B0
	ConsumerWidth   uint32                    // 0x0B8
	ConsumerHeight  uint32                    // 0x0BC
	Reserved1       [8]uint64                 // 0x0C0; [0] texture epoch, [1] vcam pid | flags<<32, [2] vcam heartbeat, [3] vcam request word
	Slots           [SlotCount]slotEntry      // 0x100
	Tail            [HeaderBytes - 0x1C0]byte // 0x1C0
}

// audioRecord is the fixed header of one record in the audio ring, followed
// by Frames*Channels*2 bytes of PCM padded to an 8-byte boundary.
type audioRecord struct {
	Magic       uint32 // 0x00
	Flags       uint32 // 0x04
	TimestampNS uint64 // 0x08 (start of the first sample)
	Frames      uint32 // 0x10
	Channels    uint32 // 0x14
	Rate        uint32 // 0x18
	Reserved    uint32 // 0x1C
}

// SlotStrideFor rounds one picture's bytes up to the slot alignment.
func SlotStrideFor(width, height int) uint32 {
	need := uint64(width) * uint64(height) * 4
	stride := (need + uint64(SlotAlign) - 1) / uint64(SlotAlign) * uint64(SlotAlign)
	if stride < uint64(SlotAlign) {
		stride = uint64(SlotAlign)
	}
	return uint32(stride)
}

// MappingSize reports how many bytes the section needs.
func MappingSize() uint64 {
	return SlotDataOffset + uint64(SlotCount)*uint64(SlotStrideFor(SlotCapacityWidth, SlotCapacityHeight))
}

// VCamMappingSize reports how many bytes the virtual-camera section needs.
func VCamMappingSize() uint64 {
	return SlotDataOffset + uint64(SlotCount)*VCamSlotStride
}

// EventName derives the wake-up event's name from the mapping name.
func EventName(mapping string) string {
	return mapping + ".frame"
}

// QueryPerformanceCounter bindings: every timestamp in the section is
// nanoseconds on the shared QPC clock, the same clock OBS's os_gettime_ns uses.
var (
	kernel32                      = windows.NewLazySystemDLL("kernel32.dll")
	procQueryPerformanceCounter   = kernel32.NewProc("QueryPerformanceCounter")
	procQueryPerformanceFrequency = kernel32.NewProc("QueryPerformanceFrequency")
	procOpenFileMappingW          = kernel32.NewProc("OpenFileMappingW")

	qpcFreqOnce sync.Once
	qpcFreq     int64
)

// openFileMapping opens an existing named section (x/sys/windows does not wrap
// OpenFileMapping).
func openFileMapping(access uint32, name *uint16) (windows.Handle, error) {
	r, _, err := procOpenFileMappingW.Call(uintptr(access), 0, uintptr(unsafe.Pointer(name)))
	if r == 0 {
		return 0, err
	}
	return windows.Handle(r), nil
}

func qpcFrequency() int64 {
	qpcFreqOnce.Do(func() {
		var freq int64
		if r, _, _ := procQueryPerformanceFrequency.Call(uintptr(unsafe.Pointer(&freq))); r == 0 || freq <= 0 {
			freq = 1
		}
		qpcFreq = freq
	})
	return qpcFreq
}

// nowNS reads the shared clock in nanoseconds.
func nowNS() int64 {
	var ticks int64
	if r, _, _ := procQueryPerformanceCounter.Call(uintptr(unsafe.Pointer(&ticks))); r == 0 {
		return 0
	}
	return qpcToNS(ticks)
}

// qpcToNS converts QPC ticks to nanoseconds with 128-bit arithmetic, matching
// libobs's os_gettime_ns.
func qpcToNS(ticks int64) int64 {
	if ticks <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(ticks), 1_000_000_000)
	q, _ := bits.Div64(hi, lo, uint64(qpcFrequency()))
	return int64(q)
}

// Publisher owns the section and writes pictures and audio into it.
type Publisher struct {
	name   string
	mapped windows.Handle
	base   uintptr
	hdr    *header
	slots  unsafe.Pointer
	stride uint64
	event  windows.Handle

	seq     uint64
	next    int
	current int

	// mu serialises the audio writer state against ResetStream (audio arrives
	// on the receiver's audio goroutine while a stream reset runs under the
	// sink's lock) and against Close, so a writer that is still running when
	// the receiver shuts down never touches an unmapped section.
	mu            sync.Mutex
	closed        bool
	audioWritePos uint64
	audioTotal    uint64
	audioNextNS   int64

	now              func() int64
	lastPublishNanos atomic.Int64
	reclaimGrace     time.Duration
	deadReader       [SlotCount]struct {
		pid     uint32
		sinceNS int64
	}
}

// NewPublisher creates the OBS section (or adopts an existing one left by a
// previous receiver while the plugin still maps it) and resets it for this
// receiver: the previous picture is retracted, slot claims are cleared, the
// generation and audio epoch advance and Consumer* fields are preserved.
//
// An existing section whose recorded producer process is still alive belongs
// to that receiver: a second receiver running at the same time gets an error
// instead of hijacking the section and interleaving two streams.
func NewPublisher(name string) (*Publisher, error) {
	return newPublisher(name, uint64(SlotStrideFor(SlotCapacityWidth, SlotCapacityHeight)))
}

// NewVCamPublisher creates the virtual-camera section with the NV12 slot
// layout. The rules are those of NewPublisher; the section carries no audio
// and the virtual camera's words (Reserved1[1..3]) are its only consumer
// state. The receiver calls it only after NewPublisher succeeded, so a
// receiver that was refused the OBS section (another receiver owns it) does
// not claim the camera section either.
func NewVCamPublisher(name string) (*Publisher, error) {
	return newPublisher(name, VCamSlotStride)
}

func newPublisher(name string, slotStride uint64) (*Publisher, error) {
	size := SlotDataOffset + uint64(SlotCount)*slotStride
	if size > 1<<29 {
		return nil, fmt.Errorf("obsfeed: slots need %d bytes, too large", size)
	}

	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("obsfeed: name: %w", err)
	}
	mapped, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE,
		uint32(size>>32), uint32(size), namePtr)
	reused := errors.Is(err, windows.ERROR_ALREADY_EXISTS)
	if err != nil && !reused {
		return nil, fmt.Errorf("obsfeed: create section %q: %w", name, err)
	}
	base, err := windows.MapViewOfFile(mapped, windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, 0, uintptr(size))
	if err != nil {
		_ = windows.CloseHandle(mapped)
		return nil, fmt.Errorf("obsfeed: map section: %w", err)
	}

	p := &Publisher{
		name:         name,
		mapped:       mapped,
		base:         base,
		stride:       slotStride,
		next:         1,
		current:      0,
		now:          nowNS,
		reclaimGrace: deadReaderReclaimGrace,
	}
	p.hdr = (*header)(unsafe.Add(unsafe.Pointer(nil), base))
	p.slots = unsafe.Add(unsafe.Pointer(p.hdr), SlotDataOffset)

	if reused {
		if p.hdr.Magic != Magic || p.hdr.Version != Version || p.hdr.HeaderBytes != HeaderBytes ||
			p.hdr.SlotCount != SlotCount || p.hdr.SlotAlign != SlotAlign ||
			p.hdr.SlotDataOffset != SlotDataOffset || p.hdr.SlotStride != slotStride ||
			p.hdr.AudioOffset != AudioOffset || p.hdr.AudioRingBytes != AudioRingBytes ||
			p.hdr.AudioRate != AudioRate || p.hdr.AudioChannels != AudioChannels ||
			p.hdr.AudioFormat != AudioFormatS16LE {
			p.Close()
			return nil, fmt.Errorf("obsfeed: existing section %q has an incompatible layout", name)
		}
		if pid := atomic.LoadUint32(&p.hdr.ProducerPID); pid != 0 && pid != uint32(windows.GetCurrentProcessId()) && processAlive(pid) {
			p.Close()
			return nil, fmt.Errorf("obsfeed: section %q is in use by producer pid %d", name, pid)
		}
		prevPublish := atomic.LoadUint64(&p.hdr.Publish)
		p.seq = max(prevPublish>>2, atomic.LoadUint64(&p.hdr.FrameSeq))
		if cur := int(prevPublish & 0x3); cur < SlotCount {
			p.current = cur
		}
		// The previous receiver owned its picture; retract it and keep the
		// sequence monotonic.
		atomic.StoreUint64(&p.hdr.Publish, 0)
		for i := 0; i < SlotCount; i++ {
			atomic.CompareAndSwapUint32(&p.hdr.Slots[i].Claim, claimWriter, claimFree)
		}
		atomic.AddUint64(&p.hdr.Generation, 1)
		atomic.StoreUint64(&p.hdr.Dropped, 0)
		atomic.StoreUint64(&p.hdr.AdapterLUID, 0)
		atomic.StoreUint32(&p.hdr.Width, 0)
		atomic.StoreUint32(&p.hdr.Height, 0)
		atomic.StoreUint32(&p.hdr.Stride, 0)
		atomic.StoreUint32(&p.hdr.PixelFormat, 0)
		atomic.StoreUint64(&p.hdr.AudioWrite, 0)
		atomic.AddUint32(&p.hdr.AudioEpoch, 1)
		atomic.StoreUint32(&p.hdr.ProducerPID, uint32(windows.GetCurrentProcessId()))
	} else {
		p.hdr.Magic = Magic
		p.hdr.Version = Version
		p.hdr.HeaderBytes = HeaderBytes
		p.hdr.SlotCount = SlotCount
		p.hdr.SlotAlign = SlotAlign
		p.hdr.SlotDataOffset = SlotDataOffset
		p.hdr.SlotStride = slotStride
		p.hdr.AudioOffset = AudioOffset
		p.hdr.AudioRingBytes = AudioRingBytes
		p.hdr.AudioRate = AudioRate
		p.hdr.AudioChannels = AudioChannels
		p.hdr.AudioFormat = AudioFormatS16LE
		p.hdr.ProducerPID = uint32(windows.GetCurrentProcessId())
		p.hdr.Generation = 1
		p.hdr.AudioEpoch = 1
	}

	evName, _ := windows.UTF16PtrFromString(EventName(name))
	if ev, err := windows.CreateEvent(nil, 0, 0, evName); err == nil || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		p.event = ev
	}
	return p, nil
}

// Name reports the mapping name.
func (p *Publisher) Name() string { return p.name }

// SlotStride reports the size of one slot.
func (p *Publisher) SlotStride() uint32 { return uint32(p.stride) }

// Heartbeat stamps the producer's liveness for the consumer.
func (p *Publisher) Heartbeat() {
	if p == nil || p.hdr == nil {
		return
	}
	atomic.StoreUint64(&p.hdr.HeartbeatNS, uint64(p.now()))
}

// ClearPicture retracts the published picture. A plugin that reads the publish
// word as zero draws nothing until a new picture is committed.
func (p *Publisher) ClearPicture() {
	if p == nil || p.hdr == nil {
		return
	}
	atomic.StoreUint64(&p.hdr.Publish, 0)
}

// BumpTextureEpoch advances the texture epoch word (Reserved1[0]). The plugin
// caches the DXGI shared textures it opened, keyed by handle and size, because
// the decoder alternates between two textures per section slot. The producer
// bumps the epoch whenever the decoder may release or replace a shared texture
// it published: Windows can recycle a released handle value for a new texture,
// and the plugin's open reference keeps the old one alive, so a cached entry
// would otherwise sample a frozen picture.
func (p *Publisher) BumpTextureEpoch() {
	if p == nil || p.hdr == nil {
		return
	}
	atomic.AddUint64(&p.hdr.Reserved1[0], 1)
}

// ResetStream ends the current stream: the picture is retracted and the audio
// ring restarts under a new epoch so the plugin drops audio from the old
// stream.
func (p *Publisher) ResetStream() {
	if p == nil || p.hdr == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.hdr == nil {
		return
	}
	atomic.StoreUint64(&p.hdr.Publish, 0)
	atomic.StoreUint64(&p.hdr.AudioWrite, 0)
	atomic.AddUint32(&p.hdr.AudioEpoch, 1)
	p.audioWritePos = 0
	p.audioTotal = 0
	p.audioNextNS = 0
}

// LastPublishNanos reports how long the most recent commit took, in
// nanoseconds.
func (p *Publisher) LastPublishNanos() int64 {
	if p == nil {
		return 0
	}
	return p.lastPublishNanos.Load()
}

// LatestSlot reports the slot index and pixel format of the newest published
// picture without copying pixels; ok is false before the first picture or
// after ClearPicture. As with Acquire, the caller must serialise this with
// writes to the publisher.
func (p *Publisher) LatestSlot() (slotIndex int, format uint32, ok bool) {
	if p == nil || p.hdr == nil {
		return 0, 0, false
	}
	publish := atomic.LoadUint64(&p.hdr.Publish)
	if publish == 0 {
		return 0, 0, false
	}
	i := int(publish & 0x3)
	if i >= SlotCount {
		return 0, 0, false
	}
	return i, atomic.LoadUint32(&p.hdr.Slots[i].Format), true
}

// ConsumerActive reports whether the OBS plugin is attached and stamped a
// heartbeat within ConsumerActiveWindow.
func (p *Publisher) ConsumerActive() bool {
	if p == nil || p.hdr == nil {
		return false
	}
	if atomic.LoadUint32(&p.hdr.ConsumerFlags)&ConsumerFlagAttached == 0 {
		return false
	}
	ns := int64(atomic.LoadUint64(&p.hdr.ConsumerNS))
	if ns == 0 {
		return false
	}
	return p.now()-ns < int64(ConsumerActiveWindow)
}

// VCamActive reports whether a DirectShow virtual camera attached to this
// section stamped a heartbeat within ConsumerActiveWindow. The Consumer*
// words (the OBS plugin's state) are not involved: on the dedicated VCamName
// section the camera is the only reader, and on the OBS section (filters that
// predate it) the camera's pid, flags and heartbeat live in Reserved1[1..2]
// so the plugin's GPU or RGBA choice is untouched.
func (p *Publisher) VCamActive() bool {
	if p == nil || p.hdr == nil {
		return false
	}
	if uint32(atomic.LoadUint64(&p.hdr.Reserved1[1])>>32)&VCamFlagAttached == 0 {
		return false
	}
	ns := int64(atomic.LoadUint64(&p.hdr.Reserved1[2]))
	if ns == 0 {
		return false
	}
	return p.now()-ns < int64(ConsumerActiveWindow)
}

// VCamRequest reports the output the attached virtual camera asked for
// (Reserved1[3]). ok is false when no request was stamped, the word carries
// another request version or a pid other than the attach word's, or the size
// or format is unusable; the producer then publishes the source-size NV12
// picture when the decoded dimensions are even and fit the slot, and the CPU
// RGBA picture otherwise.
func (p *Publisher) VCamRequest() (VCamRequest, bool) {
	if p == nil || p.hdr == nil {
		return VCamRequest{}, false
	}
	w := atomic.LoadUint64(&p.hdr.Reserved1[VCamRequestWord])
	if uint32(w>>40)&0xFF != vcamRequestVersion {
		return VCamRequest{}, false
	}
	attach := atomic.LoadUint64(&p.hdr.Reserved1[1])
	if uint32(w>>48)&0xFFFF != uint32(attach)&0xFFFF {
		return VCamRequest{}, false
	}
	req := VCamRequest{
		Width:  int(w & 0xFFFF),
		Height: int((w >> 16) & 0xFFFF),
		Format: int((w >> 32) & 0xF),
	}
	if req.Width < 2 || req.Height < 2 || req.Width%2 != 0 || req.Height%2 != 0 ||
		req.Width > SlotCapacityWidth || req.Height > SlotCapacityHeight {
		return VCamRequest{}, false
	}
	if req.Format != VCamFormatNV12 && req.Format != VCamFormatYUY2 && req.Format != VCamFormatRGB24 {
		return VCamRequest{}, false
	}
	luma := uint64(req.Width) * uint64(req.Height)
	if luma > uint64(p.stride) || luma/2 > uint64(p.stride)-luma {
		return VCamRequest{}, false
	}
	return req, true
}

// Rect is a pixel rectangle; FitRect mirrors vircam_fit_rect in
// virtual-camera/src/vircam_format.cpp.
type Rect struct {
	X, Y, W, H int
}

// FitRect computes the aspect-preserving fit of a srcW x srcH picture into
// dstW x dstH: centred, with even coordinates and extents so chroma planes
// stay aligned. The integer rounding is identical to vircam_fit_rect on the
// native side, so the producer's letterbox and the camera's agree pixel for
// pixel.
func FitRect(srcW, srcH, dstW, dstH int) Rect {
	r := Rect{W: dstW &^ 1, H: dstH &^ 1}
	if srcW <= 0 || srcH <= 0 || r.W < 2 || r.H < 2 {
		return r
	}
	boxW, boxH := r.W, r.H
	var w, h int
	if int64(boxW)*int64(srcH) <= int64(boxH)*int64(srcW) {
		w = boxW
		h = int((int64(srcH)*int64(boxW)*2 + int64(srcW)) / (2 * int64(srcW)))
	} else {
		h = boxH
		w = int((int64(srcW)*int64(boxH)*2 + int64(srcH)) / (2 * int64(srcH)))
	}
	w &^= 1
	h &^= 1
	if w < 2 {
		w = 2
	}
	if h < 2 {
		h = 2
	}
	if w > boxW {
		w = boxW
	}
	if h > boxH {
		h = boxH
	}
	r.W, r.H = w, h
	r.X = ((boxW - w) / 2) &^ 1
	r.Y = ((boxH - h) / 2) &^ 1
	return r
}

// ConsumerStats is one snapshot of the plugin's consumer words.
type ConsumerStats struct {
	PID          uint32
	Flags        uint32
	Adopted      uint64
	AgeNanos     int64
	WantGPU      bool
	Width        uint32
	Height       uint32
	Published    uint64
	AudioEpoch   uint32
	AudioWritten uint64
}

// ConsumerStats reads the consumer and progress words.
func (p *Publisher) ConsumerStats() ConsumerStats {
	if p == nil || p.hdr == nil {
		return ConsumerStats{}
	}
	var age int64
	if ns := int64(atomic.LoadUint64(&p.hdr.ConsumerNS)); ns != 0 {
		age = p.now() - ns
	}
	flags := atomic.LoadUint32(&p.hdr.ConsumerFlags)
	return ConsumerStats{
		PID:          atomic.LoadUint32(&p.hdr.ConsumerPID),
		Flags:        flags,
		Adopted:      atomic.LoadUint64(&p.hdr.ConsumerAdopted),
		AgeNanos:     age,
		WantGPU:      flags&ConsumerFlagWantGPU != 0,
		Width:        atomic.LoadUint32(&p.hdr.ConsumerWidth),
		Height:       atomic.LoadUint32(&p.hdr.ConsumerHeight),
		Published:    atomic.LoadUint64(&p.hdr.FrameSeq),
		AudioEpoch:   atomic.LoadUint32(&p.hdr.AudioEpoch),
		AudioWritten: atomic.LoadUint64(&p.hdr.AudioWrite),
	}
}

// Claim is one slot reserved for a picture. The slot stays in the writer
// state, where a consumer cannot adopt it, until Commit publishes it or Cancel
// gives it back.
type Claim struct {
	pub       *Publisher
	index     int
	width     int
	height    int
	rowStride int
	format    uint32
	pixels    []byte
	uv        []byte // NV12 chroma plane; nil for RGBA claims
	done      bool
}

// Acquire reserves a free slot for an RGBA picture of width x height. The
// caller must serialise Acquire/Commit/Cancel with other calls on the same
// publisher (the frame sink's lock does that). It returns ErrNoSlot when every
// slot is held.
func (p *Publisher) Acquire(width, height int) (*Claim, error) {
	if p == nil || p.hdr == nil {
		return nil, errors.New("obsfeed: publisher is closed")
	}
	if width <= 0 || height <= 0 {
		return nil, errors.New("obsfeed: empty image")
	}
	rowStride := width * 4
	need := uint64(rowStride) * uint64(height)
	if need > p.stride {
		return nil, fmt.Errorf("obsfeed: frame of %dx%d needs %d bytes, slot holds %d", width, height, need, p.stride)
	}
	i := p.claimSlot()
	if i < 0 {
		atomic.AddUint64(&p.hdr.Dropped, 1)
		return nil, ErrNoSlot
	}
	dst := unsafe.Slice((*byte)(unsafe.Add(p.slots, uintptr(i)*uintptr(p.stride))), int(p.stride))
	return &Claim{
		pub:       p,
		index:     i,
		width:     width,
		height:    height,
		rowStride: rowStride,
		format:    FormatRGBA,
		pixels:    dst[:need],
	}, nil
}

// AcquireNV12 reserves a free slot for a tightly packed NV12 picture of
// width x height (even, at least 2x2): Pixels() is the whole picture
// (width*height luma bytes followed by width*height/2 interleaved CbCr bytes,
// row stride width for both planes) and UV() is the chroma half of it.
// Commit it with CommitNV12.
func (p *Publisher) AcquireNV12(width, height int) (*Claim, error) {
	if p == nil || p.hdr == nil {
		return nil, errors.New("obsfeed: publisher is closed")
	}
	if width < 2 || height < 2 || width%2 != 0 || height%2 != 0 ||
		width > SlotCapacityWidth || height > SlotCapacityHeight {
		return nil, fmt.Errorf("obsfeed: NV12 picture %dx%d needs even dimensions within %dx%d", width, height, SlotCapacityWidth, SlotCapacityHeight)
	}
	luma := uint64(width) * uint64(height)
	if luma > uint64(p.stride) || luma/2 > uint64(p.stride)-luma {
		return nil, fmt.Errorf("obsfeed: NV12 frame of %dx%d needs %d bytes, slot holds %d", width, height, luma+luma/2, p.stride)
	}
	need := int(luma + luma/2)
	i := p.claimSlot()
	if i < 0 {
		atomic.AddUint64(&p.hdr.Dropped, 1)
		return nil, ErrNoSlot
	}
	dst := unsafe.Slice((*byte)(unsafe.Add(p.slots, uintptr(i)*uintptr(p.stride))), need)
	return &Claim{
		pub:       p,
		index:     i,
		width:     width,
		height:    height,
		rowStride: width,
		format:    FormatNV12,
		pixels:    dst[:need],
		uv:        dst[int(luma):need],
	}, nil
}

// Index reports the claimed slot index (0..SlotCount-1), or -1 if nil.
func (c *Claim) Index() int {
	if c == nil {
		return -1
	}
	return c.index
}

// Pixels is the mapped buffer to fill: for RGBA, height rows of Stride()
// bytes; for NV12, the whole tightly packed picture (luma then chroma).
func (c *Claim) Pixels() []byte { return c.pixels }

// UV is the mapped NV12 chroma plane (the second half of Pixels(), height/2
// rows of width interleaved CbCr bytes), or nil for an RGBA claim.
func (c *Claim) UV() []byte { return c.uv }

// Stride is the row stride, in bytes: width*4 for RGBA, width for NV12.
func (c *Claim) Stride() int { return c.rowStride }

// Format reports the picture format the claim was acquired for.
func (c *Claim) Format() uint32 { return c.format }

// Commit publishes the filled slot as a CPU RGBA picture.
func (c *Claim) Commit() {
	if c == nil || c.format != FormatRGBA {
		return
	}
	c.commit(FormatRGBA, 0, 0, 0)
}

// CommitNV12 publishes the filled slot as a tightly packed NV12 picture with
// the colour metadata in color (NV12ColorBT709Studio; other values are
// rejected by readers).
func (c *Claim) CommitNV12(color uint32) {
	if c == nil || c.format != FormatNV12 {
		return
	}
	c.commit(FormatNV12, 0, 0, color)
}

// CommitGPU publishes a DXGI shared texture for this slot (reserved for a
// future GPU zero-copy picture).
func (c *Claim) CommitGPU(sharedHandle uintptr, adapterLUID uint64) {
	c.commit(FormatDXGIBGRA, uint64(sharedHandle), adapterLUID, 0)
}

func (c *Claim) commit(format uint32, sharedHandle uint64, adapterLUID uint64, flags uint32) {
	if c == nil || c.done {
		return
	}
	c.done = true
	p := c.pub
	start := p.now()

	atomic.StoreUint64(&p.hdr.AdapterLUID, adapterLUID)
	atomic.StoreUint32(&p.hdr.Width, uint32(c.width))
	atomic.StoreUint32(&p.hdr.Height, uint32(c.height))
	atomic.StoreUint32(&p.hdr.Stride, uint32(c.rowStride))
	atomic.StoreUint32(&p.hdr.PixelFormat, format)

	slot := &p.hdr.Slots[c.index]
	p.seq++
	slot.Seq++
	slot.FrameSeq = p.seq
	slot.Flags = flags
	slot.Width = uint32(c.width)
	slot.Height = uint32(c.height)
	slot.Stride = uint32(c.rowStride)
	slot.Format = format
	slot.SharedHandle = sharedHandle
	slot.WriterPID = p.hdr.ProducerPID
	slot.WriteNS = uint64(p.now())

	atomic.StoreUint32(&slot.Claim, claimFree)
	atomic.StoreUint64(&p.hdr.Publish, p.seq<<2|uint64(c.index))
	atomic.AddUint64(&p.hdr.FrameSeq, 1)
	p.current = c.index

	if p.event != 0 {
		_ = windows.SetEvent(p.event)
	}
	published := p.now()
	atomic.StoreUint64(&p.hdr.LastPublishNS, uint64(published))
	atomic.StoreUint64(&p.hdr.HeartbeatNS, uint64(published))
	if start > 0 && published >= start {
		p.lastPublishNanos.Store(published - start)
	}
}

// Cancel gives the slot back without publishing it.
func (c *Claim) Cancel() {
	if c == nil || c.done {
		return
	}
	c.done = true
	atomic.StoreUint32(&c.pub.hdr.Slots[c.index].Claim, claimFree)
}

// Publish copies one tightly packed RGBA picture into a claimed slot.
func (p *Publisher) Publish(width, height, imgStride int, pixels []byte) error {
	rowBytes := width * 4
	if width <= 0 || height <= 0 {
		return errors.New("obsfeed: empty image")
	}
	if imgStride < rowBytes {
		return fmt.Errorf("obsfeed: stride %d shorter than a row (%d)", imgStride, rowBytes)
	}
	if need := (height-1)*imgStride + rowBytes; len(pixels) < need {
		return fmt.Errorf("obsfeed: pixels are %d bytes, need %d", len(pixels), need)
	}
	c, err := p.Acquire(width, height)
	if err != nil {
		if errors.Is(err, ErrNoSlot) {
			return nil
		}
		return err
	}
	dst := c.Pixels()
	if imgStride == rowBytes {
		copy(dst, pixels)
	} else {
		for y := 0; y < height; y++ {
			copy(dst[y*rowBytes:(y+1)*rowBytes], pixels[y*imgStride:y*imgStride+rowBytes])
		}
	}
	c.Commit()
	return nil
}

// processAlive reports whether pid names a running process. When the process
// cannot be opened (for example an elevated receiver) it is assumed alive, so
// a section is never taken from a receiver that might still be publishing.
func processAlive(pid uint32) bool {
	if pid == 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return !errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return true
	}
	return ev == uint32(windows.WAIT_TIMEOUT)
}

func (p *Publisher) claimSlot() int {
	slots := SlotCount
	if atomic.LoadUint64(&p.hdr.Publish) != 0 {
		slots--
	}
	// A reader killed while it held a slot (a crashed OBS) leaves the claim
	// behind forever. The reader stamps its PID before claiming (and puts the
	// old value back when the claim fails), so a claim whose owner is gone can
	// be taken back after a brief grace window to tolerate a swap-and-restore
	// race if another contending reader dies mid-attempt. This pass runs
	// before the free search so even a single dead claim is healed while other
	// slots are free.
	for offset := 1; offset <= slots; offset++ {
		i := (p.current + offset) % SlotCount
		slot := &p.hdr.Slots[i]
		if atomic.LoadUint32(&slot.Claim) != claimReader {
			p.deadReader[i].pid = 0
			p.deadReader[i].sinceNS = 0
			continue
		}
		pid := atomic.LoadUint32(&slot.ReaderPID)
		if pid == 0 || processAlive(pid) {
			p.deadReader[i].pid = 0
			p.deadReader[i].sinceNS = 0
			continue
		}
		now := p.now()
		d := &p.deadReader[i]
		if d.pid != pid || d.sinceNS == 0 || now < d.sinceNS {
			d.pid = pid
			d.sinceNS = now
			continue
		}
		if p.reclaimGrace > 0 && now-d.sinceNS < int64(p.reclaimGrace) {
			continue
		}
		if atomic.LoadUint32(&slot.Claim) != claimReader || atomic.LoadUint32(&slot.ReaderPID) != pid || processAlive(pid) {
			d.pid = 0
			d.sinceNS = 0
			continue
		}
		if atomic.CompareAndSwapUint32(&slot.Claim, claimReader, claimWriter) {
			d.pid = 0
			d.sinceNS = 0
			return i
		}
	}
	for offset := 1; offset <= slots; offset++ {
		i := (p.current + offset) % SlotCount
		if atomic.CompareAndSwapUint32(&p.hdr.Slots[i].Claim, claimFree, claimWriter) {
			return i
		}
	}
	return -1
}

// WriteAudio appends 48 kHz stereo PCM (interleaved signed 16-bit) to the
// audio ring while the OBS plugin is attached and rendering. Other rates or
// layouts are ignored, as they are by the live output. Each record carries the
// timestamp of its first sample on the shared clock; a gap longer than 100 ms
// restarts the timeline at the current time.
func (p *Publisher) WriteAudio(samples []int16, sampleRate, channels int) {
	if p == nil || len(samples) < channels || sampleRate != AudioRate || channels != AudioChannels || len(samples)%channels != 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.hdr == nil {
		return
	}
	if !p.ConsumerActive() {
		return
	}
	now := p.now()
	ring := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(p.hdr), AudioOffset)), int(AudioRingBytes))
	ringSize := uint64(AudioRingBytes)
	frames := len(samples) / AudioChannels
	for frames > 0 {
		n := min(frames, audioMaxFrames)
		recLen := audioRecordLen(n)
		skip := p.audioWritePos+recLen > ringSize
		if left := ringSize - p.audioWritePos - recLen; !skip && left > 0 && left < AudioRecordHeader {
			// The rest of the ring would be too short for a skip record, and a
			// reader there loses the record that follows. Leave room for one by
			// holding back a few frames, or start a tiny block at offset zero.
			if n > audioTailFrames {
				n -= audioTailFrames
				recLen = audioRecordLen(n)
			} else {
				skip = true
			}
		}
		dur := int64(n) * 1_000_000_000 / AudioRate
		start := p.audioNextNS
		if start == 0 || now > start+audioGapNS || now+audioGapNS < start {
			start = now - dur
		}
		p.audioNextNS = start + dur

		dataLen := uint64(n) * AudioChannels * 2
		if skip {
			// Pad the rest of the ring with a skip record so the next record
			// starts at offset zero.
			pad := (*audioRecord)(unsafe.Pointer(&ring[p.audioWritePos]))
			*pad = audioRecord{Magic: AudioRecordMagic, Flags: audioRecordFlagSkip}
			p.audioTotal += ringSize - p.audioWritePos
			p.audioWritePos = 0
			atomic.StoreUint64(&p.hdr.AudioWrite, p.audioTotal)
		}
		rec := (*audioRecord)(unsafe.Pointer(&ring[p.audioWritePos]))
		*rec = audioRecord{
			Magic:       AudioRecordMagic,
			TimestampNS: uint64(start),
			Frames:      uint32(n),
			Channels:    AudioChannels,
			Rate:        AudioRate,
		}
		dst := ring[p.audioWritePos+AudioRecordHeader : p.audioWritePos+AudioRecordHeader+dataLen]
		for i, s := range samples[:n*AudioChannels] {
			binary.LittleEndian.PutUint16(dst[i*2:], uint16(s))
		}
		for i := uint64(AudioRecordHeader) + dataLen; i < recLen; i++ {
			ring[p.audioWritePos+i] = 0
		}
		p.audioTotal += recLen
		p.audioWritePos += recLen
		if p.audioWritePos == ringSize {
			p.audioWritePos = 0
		}
		atomic.StoreUint64(&p.hdr.AudioWrite, p.audioTotal)
		samples = samples[n*AudioChannels:]
		frames -= n
	}
	if p.event != 0 {
		_ = windows.SetEvent(p.event)
	}
}

// audioTailFrames is the frame count whose samples take as much room as a
// record header.
const audioTailFrames = AudioRecordHeader / (AudioChannels * 2)

// audioRecordLen is the ring space a record of n frames takes, padded to eight
// bytes.
func audioRecordLen(n int) uint64 {
	return (uint64(AudioRecordHeader) + uint64(n)*AudioChannels*2 + 7) &^ 7
}

// Close unmaps the section. The name disappears with the last handle. It
// takes the audio writer lock, so a WriteAudio still running on another
// goroutine (an Android audio pump at shutdown) finishes before the view is
// unmapped and later calls become no-ops.
func (p *Publisher) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	if p.event != 0 {
		_ = windows.CloseHandle(p.event)
		p.event = 0
	}
	if p.base != 0 {
		_ = windows.UnmapViewOfFile(p.base)
		p.base = 0
		p.hdr = nil
	}
	if p.mapped != 0 {
		_ = windows.CloseHandle(p.mapped)
		p.mapped = 0
	}
}

// Picture is a detached copy of one published frame.
type Picture struct {
	Width, Height int
	Stride        int
	// Pixels holds the RGBA bytes (stride*height) for FormatRGBA, or the NV12
	// luma plane (width*height bytes) for FormatNV12.
	Pixels []byte
	// Format is FormatRGBA or FormatNV12.
	Format uint32
	// UV is the NV12 chroma plane (width*height/2 bytes, interleaved CbCr,
	// row stride width); nil for RGBA.
	UV []byte
	// Color is the NV12 colour metadata (NV12ColorBT709Studio); 0 for RGBA.
	Color uint32
	Seq   uint64
}

// AudioChunk is one PCM record read from the ring.
type AudioChunk struct {
	TimestampNS uint64
	Frames      uint32
	PCM         []byte // interleaved signed 16-bit little-endian, Frames*4 bytes
}

// Consumer is a Go reader of the section: the reference implementation of the
// protocol the OBS plugin mirrors in C. It attaches by stamping ConsumerFlags
// and ConsumerNS and reads pictures and audio through their rings.
type Consumer struct {
	mapped windows.Handle
	base   uintptr
	hdr    *header
	slots  unsafe.Pointer
	stride uint64
	pid    uint32
	now    func() int64

	generation     uint64
	lastSeq        uint64
	audioEpoch     uint32
	audioReadTotal uint64
	audioReadPos   uint64

	// Virtual camera reference state: the flags last passed to
	// AttachVirtualCamera and whether this consumer currently counts as an
	// attached camera instance. vcamRequest is the request word last stamped
	// by SetVirtualCameraRequest (0 when none), re-stamped by
	// VirtualCameraHeartbeat like the attach word.
	vcamFlags    uint32
	vcamAttached bool
	vcamRequest  uint64
	name         string
}

// vcamAttachments counts the attached camera instances per section, mirroring
// the process-wide attachment count in the DirectShow filter: the shared word
// is cleared only when the last camera in this process detaches, so one
// instance stopping never detaches another instance in the same process.
// Separate mappings of the same section share one count.
var vcamAttachments struct {
	mu     sync.Mutex
	counts map[string]int
}

// OpenConsumer maps an existing section and attaches as a consumer.
func OpenConsumer(name string) (*Consumer, error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("obsfeed: name: %w", err)
	}
	mapped, err := openFileMapping(windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, namePtr)
	if err != nil {
		return nil, fmt.Errorf("obsfeed: open section %q: %w", name, err)
	}
	base, err := windows.MapViewOfFile(mapped, windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, 0, 0)
	if err != nil {
		_ = windows.CloseHandle(mapped)
		return nil, fmt.Errorf("obsfeed: map section: %w", err)
	}
	c := &Consumer{
		mapped: mapped,
		base:   base,
		pid:    uint32(windows.GetCurrentProcessId()),
		now:    nowNS,
		name:   name,
	}
	var mbi windows.MemoryBasicInformation
	if err := windows.VirtualQuery(base, &mbi, unsafe.Sizeof(mbi)); err != nil {
		c.Close()
		return nil, fmt.Errorf("obsfeed: query section %q: %w", name, err)
	}
	if uint64(mbi.RegionSize) < uint64(HeaderBytes) {
		c.Close()
		return nil, fmt.Errorf("obsfeed: section %q too small (%d bytes)", name, mbi.RegionSize)
	}
	c.hdr = (*header)(unsafe.Add(unsafe.Pointer(nil), base))
	if c.hdr.Magic != Magic || c.hdr.Version != Version || c.hdr.HeaderBytes != HeaderBytes ||
		c.hdr.SlotCount != SlotCount || c.hdr.SlotAlign != SlotAlign ||
		c.hdr.SlotDataOffset != SlotDataOffset || c.hdr.AudioOffset != AudioOffset ||
		c.hdr.AudioRingBytes != AudioRingBytes || c.hdr.AudioRate != AudioRate ||
		c.hdr.AudioChannels != AudioChannels || c.hdr.AudioFormat != AudioFormatS16LE {
		c.Close()
		return nil, fmt.Errorf("obsfeed: section %q has an incompatible layout", name)
	}
	if c.hdr.SlotStride != uint64(SlotStrideFor(SlotCapacityWidth, SlotCapacityHeight)) && c.hdr.SlotStride != VCamSlotStride {
		c.Close()
		return nil, fmt.Errorf("obsfeed: section %q has an incompatible slot stride", name)
	}
	need := SlotDataOffset + uint64(SlotCount)*c.hdr.SlotStride
	if need < SlotDataOffset || uint64(mbi.RegionSize) < need {
		c.Close()
		return nil, fmt.Errorf("obsfeed: section %q view (%d bytes) smaller than slots (%d bytes)", name, mbi.RegionSize, need)
	}
	c.stride = c.hdr.SlotStride
	c.slots = unsafe.Add(unsafe.Pointer(c.hdr), SlotDataOffset)
	c.generation = atomic.LoadUint64(&c.hdr.Generation)
	c.audioEpoch = atomic.LoadUint32(&c.hdr.AudioEpoch)
	c.attach()
	return c, nil
}

func (c *Consumer) attach() {
	atomic.StoreUint32(&c.hdr.ConsumerPID, c.pid)
	atomic.StoreUint64(&c.hdr.ConsumerNS, uint64(c.now()))
	atomic.StoreUint32(&c.hdr.ConsumerFlags, ConsumerFlagAttached)
}

// Heartbeat stamps the consumer's liveness; the plugin does the same in every
// video_render.
func (c *Consumer) Heartbeat() {
	if c == nil || c.hdr == nil {
		return
	}
	atomic.StoreUint64(&c.hdr.ConsumerNS, uint64(c.now()))
}

// SetWantGPU advertises whether this consumer can sample DXGI shared textures.
// The plugin sets the same flag before its first render; the producer switches
// to GPU slots only while it is set.
func (c *Consumer) SetWantGPU(want bool) {
	if c == nil || c.hdr == nil {
		return
	}
	flags := atomic.LoadUint32(&c.hdr.ConsumerFlags)
	if want {
		flags |= ConsumerFlagWantGPU
	} else {
		flags &^= ConsumerFlagWantGPU
	}
	atomic.StoreUint32(&c.hdr.ConsumerFlags, flags)
}

// Detach clears the attached flag when this consumer is the recorded one.
func (c *Consumer) Detach() {
	if c == nil || c.hdr == nil {
		return
	}
	if atomic.LoadUint32(&c.hdr.ConsumerPID) == c.pid {
		atomic.StoreUint32(&c.hdr.ConsumerFlags, 0)
	}
}

// AttachVirtualCamera stamps the DirectShow virtual camera words
// (Reserved1[1..2]) as this process, leaving the OBS plugin's Consumer* words
// untouched. The C filter mirrors this and the two other virtual camera calls.
// The flags are remembered so VirtualCameraHeartbeat re-stamps the same word.
func (c *Consumer) AttachVirtualCamera(flags uint32) {
	if c == nil || c.hdr == nil {
		return
	}
	c.vcamFlags = flags
	atomic.StoreUint64(&c.hdr.Reserved1[2], uint64(c.now()))
	atomic.StoreUint64(&c.hdr.Reserved1[1], uint64(flags)<<32|uint64(c.pid))
	if !c.vcamAttached {
		c.vcamAttached = true
		vcamAttachments.mu.Lock()
		if vcamAttachments.counts == nil {
			vcamAttachments.counts = make(map[string]int)
		}
		vcamAttachments.counts[c.name]++
		vcamAttachments.mu.Unlock()
	}
}

// SetVirtualCameraRequest stamps the virtual camera request word
// (Reserved1[3]) the way the DirectShow filter does once it knows the
// negotiated output: the producer then builds the picture at that size and
// format while the camera is attached. The word is remembered and re-stamped
// by VirtualCameraHeartbeat if another instance replaced it, and cleared by
// DetachVirtualCamera with the attach word. The C filter mirrors this.
func (c *Consumer) SetVirtualCameraRequest(width, height, format int) {
	if c == nil || c.hdr == nil {
		return
	}
	c.vcamRequest = EncodeVCamRequest(width, height, format, int(c.pid))
	atomic.StoreUint64(&c.hdr.Reserved1[VCamRequestWord], c.vcamRequest)
}

// VirtualCameraHeartbeat stamps the virtual camera's liveness; the producer
// publishes while it stays fresh. When another camera process or a detach
// replaced the PID/flags word, it stamps this instance's attach word (with the
// flags passed to AttachVirtualCamera) again, so one camera stopping never
// leaves the others detached.
func (c *Consumer) VirtualCameraHeartbeat() {
	if c == nil || c.hdr == nil || !c.vcamAttached {
		return
	}
	atomic.StoreUint64(&c.hdr.Reserved1[2], uint64(c.now()))
	want := uint64(c.vcamFlags)<<32 | uint64(c.pid)
	if atomic.LoadUint64(&c.hdr.Reserved1[1]) != want {
		atomic.StoreUint64(&c.hdr.Reserved1[1], want)
	}
	if c.vcamRequest != 0 && atomic.LoadUint64(&c.hdr.Reserved1[VCamRequestWord]) != c.vcamRequest {
		atomic.StoreUint64(&c.hdr.Reserved1[VCamRequestWord], c.vcamRequest)
	}
}

// DetachVirtualCamera drops this instance's attachment. The shared word is
// cleared only when it was the last attached camera instance in this process,
// and only when it still holds this process's PID: the compare-and-swap leaves
// a word another process wrote concurrently untouched.
func (c *Consumer) DetachVirtualCamera() {
	if c == nil || c.hdr == nil || !c.vcamAttached {
		return
	}
	c.vcamAttached = false
	left := 0
	vcamAttachments.mu.Lock()
	if vcamAttachments.counts != nil {
		if vcamAttachments.counts[c.name] > 0 {
			vcamAttachments.counts[c.name]--
		}
		left = vcamAttachments.counts[c.name]
		if left <= 0 {
			delete(vcamAttachments.counts, c.name)
		}
	}
	vcamAttachments.mu.Unlock()
	if left > 0 {
		return
	}
	for {
		old := atomic.LoadUint64(&c.hdr.Reserved1[1])
		if uint32(old) != c.pid {
			return
		}
		if atomic.CompareAndSwapUint64(&c.hdr.Reserved1[1], old, 0) {
			atomic.StoreUint64(&c.hdr.Reserved1[VCamRequestWord], 0)
			return
		}
	}
}

// Close releases the mapping.
func (c *Consumer) Close() {
	if c == nil {
		return
	}
	c.DetachVirtualCamera()
	c.Detach()
	if c.base != 0 {
		_ = windows.UnmapViewOfFile(c.base)
		c.base = 0
		c.hdr = nil
	}
	if c.mapped != 0 {
		_ = windows.CloseHandle(c.mapped)
		c.mapped = 0
	}
}

// Latest copies the newest published CPU picture out of its slot: RGBA
// (FormatRGBA) or tightly packed NV12 (FormatNV12). It reports false before
// the first picture, when the picture was retracted, when the newest slot
// carries another format, or when an NV12 slot's size, stride, colour or
// payload bounds are invalid.
func (c *Consumer) Latest() (Picture, bool) {
	if c == nil || c.hdr == nil {
		return Picture{}, false
	}
	if g := atomic.LoadUint64(&c.hdr.Generation); g != c.generation {
		// A restarted receiver reused the section: forget the old sequence.
		c.generation = g
		c.lastSeq = 0
	}
	publish := atomic.LoadUint64(&c.hdr.Publish)
	if publish == 0 {
		return Picture{}, false
	}
	i := int(publish & 0x3)
	if i >= SlotCount {
		return Picture{}, false
	}
	seq := publish >> 2
	slot := &c.hdr.Slots[i]
	// Stamp the owner before the claim: the producer reads ReaderPID to tell
	// a live reader from one that died holding the slot. A failed attempt puts
	// the previous value back, so it never makes a dead claim look owned by
	// this live reader (which would block the producer from taking it back).
	prev := atomic.SwapUint32(&slot.ReaderPID, c.pid)
	if !atomic.CompareAndSwapUint32(&slot.Claim, claimFree, claimReader) {
		atomic.CompareAndSwapUint32(&slot.ReaderPID, c.pid, prev)
		return Picture{}, false
	}
	defer atomic.StoreUint32(&slot.Claim, claimFree)
	// The producer may have rewritten and republished this slot after the
	// publish word was read: its frame_seq then names a newer picture, so
	// this publish is stale and the next call adopts the newer one.
	if atomic.LoadUint64(&slot.FrameSeq) != seq {
		return Picture{}, false
	}
	width, height, stride, format := int(slot.Width), int(slot.Height), int(slot.Stride), slot.Format
	if width <= 0 || height <= 0 {
		return Picture{}, false
	}
	base := unsafe.Add(c.slots, uintptr(i)*uintptr(c.stride))
	var pic Picture
	switch format {
	case FormatRGBA:
		if stride != width*4 {
			return Picture{}, false
		}
		need := uint64(stride) * uint64(height)
		if need > uint64(c.stride) {
			return Picture{}, false
		}
		out := make([]byte, int(need))
		copy(out, unsafe.Slice((*byte)(base), int(need)))
		pic = Picture{Width: width, Height: height, Stride: stride, Pixels: out, Format: FormatRGBA}
	case FormatNV12:
		flags := atomic.LoadUint32(&slot.Flags)
		if width < 2 || height < 2 || width%2 != 0 || height%2 != 0 || stride != width ||
			flags != NV12ColorBT709Studio {
			return Picture{}, false
		}
		luma := uint64(slot.Width) * uint64(slot.Height)
		if luma > uint64(c.stride) || luma/2 > uint64(c.stride)-luma {
			return Picture{}, false
		}
		yLen := int(luma)
		uvLen := yLen / 2
		y := make([]byte, yLen)
		uv := make([]byte, uvLen)
		buf := unsafe.Slice((*byte)(base), yLen+uvLen)
		copy(y, buf[:yLen])
		copy(uv, buf[yLen:])
		pic = Picture{Width: width, Height: height, Stride: width, Pixels: y, UV: uv, Format: FormatNV12, Color: flags}
	default:
		return Picture{}, false
	}
	pic.Seq = seq
	c.lastSeq = seq
	atomic.AddUint64(&c.hdr.ConsumerAdopted, 1)
	atomic.StoreUint32(&c.hdr.ConsumerWidth, uint32(width))
	atomic.StoreUint32(&c.hdr.ConsumerHeight, uint32(height))
	return pic, true
}

// ReadAudio returns the PCM records committed since the previous call. When
// the producer is within half a ring of lapping the reader (more than the ring
// holds minus that margin waiting), the backlog is dropped and reading restarts
// at the next committed record, so a stalled reader never reads a record the
// producer is overwriting. A new audio epoch (stream reset or receiver restart)
// restarts reading at the beginning of the ring.
func (c *Consumer) ReadAudio() []AudioChunk {
	if c == nil || c.hdr == nil {
		return nil
	}
	if epoch := atomic.LoadUint32(&c.hdr.AudioEpoch); epoch != c.audioEpoch {
		c.audioEpoch = epoch
		c.audioReadTotal = 0
		c.audioReadPos = 0
	}
	write := atomic.LoadUint64(&c.hdr.AudioWrite)
	ringSize := uint64(AudioRingBytes)
	if write < c.audioReadTotal {
		c.audioReadTotal = 0
		c.audioReadPos = 0
	}
	if write-c.audioReadTotal > ringSize-uint64(audioOverrunMargin) {
		c.audioReadTotal = write
		c.audioReadPos = write % ringSize
		return nil
	}
	ring := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(c.hdr), AudioOffset)), int(AudioRingBytes))
	var out []AudioChunk
	for write-c.audioReadTotal >= AudioRecordHeader {
		if c.audioReadPos > ringSize || ringSize-c.audioReadPos < AudioRecordHeader {
			c.audioReadTotal = write
			c.audioReadPos = write % ringSize
			return out
		}
		rec := (*audioRecord)(unsafe.Pointer(&ring[c.audioReadPos]))
		if rec.Magic != AudioRecordMagic {
			c.audioReadTotal = write
			c.audioReadPos = write % ringSize
			return out
		}
		if rec.Flags&audioRecordFlagSkip != 0 {
			pad := ringSize - c.audioReadPos
			if pad > write-c.audioReadTotal {
				c.audioReadTotal = write
				c.audioReadPos = write % ringSize
				return out
			}
			c.audioReadTotal += pad
			c.audioReadPos = 0
			continue
		}
		frames := uint64(rec.Frames)
		if frames == 0 || frames > audioMaxFrames || rec.Channels != AudioChannels || rec.Rate != AudioRate {
			c.audioReadTotal = write
			c.audioReadPos = write % ringSize
			return out
		}
		dataLen := frames * AudioChannels * 2
		recLen := (uint64(AudioRecordHeader) + dataLen + 7) &^ 7
		if c.audioReadPos+recLen > ringSize {
			c.audioReadTotal = write
			c.audioReadPos = write % ringSize
			return out
		}
		if write-c.audioReadTotal < recLen {
			break // the record is still being committed
		}
		pcm := make([]byte, dataLen)
		copy(pcm, ring[c.audioReadPos+AudioRecordHeader:c.audioReadPos+AudioRecordHeader+dataLen])
		out = append(out, AudioChunk{TimestampNS: rec.TimestampNS, Frames: uint32(frames), PCM: pcm})
		c.audioReadTotal += recLen
		c.audioReadPos += recLen
		if c.audioReadPos == ringSize {
			c.audioReadPos = 0
		}
	}
	return out
}
