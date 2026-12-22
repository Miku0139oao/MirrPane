package decode

import (
	"fmt"
	"unsafe"
)

// packetPool reuses FFmpeg packet buffers for video access units. av_new_packet
// allocates on the NT heap, which switches to VirtualAlloc above about 1 MiB:
// every access unit at or above 1016 KiB (4K IDRs, high-bitrate keyframes) paid
// a 0.2-0.5 ms spike and the matching page faults. A slot is an av_malloc'd
// buffer wrapped by one AVBufferRef the pool keeps; each packet takes a
// reference to it, and a slot is reusable once its reference count is back to
// one (FFmpeg has released the packet).
type packetPool struct {
	ff    *ffmpegAPI
	slots []packetSlot
}

type packetSlot struct {
	data *byte   // av_malloc buffer: payload followed by inputPadding zero bytes
	base uintptr // pool's AVBufferRef; refcount 1 while idle
	size int
}

// maxPacketSlots bounds the pooled buffers kept per decoder. When every slot
// is still referenced by FFmpeg the packet falls back to av_new_packet.
const maxPacketSlots = 4

// fill prepares packet with data, taking a reference to an idle pooled buffer
// when one holds at least len(data)+inputPadding bytes. It reports whether the
// pooled path was used; when it returns false without an error the caller
// should fill the packet the ordinary way.
func (p *packetPool) fill(packet *avPacket, data []byte) (bool, error) {
	if len(data) > 16<<20 {
		return false, fmt.Errorf("decode: packet exceeds 16 MiB")
	}
	if p.ff == nil || p.ff.malloc == nil || p.ff.bufferCreate == nil || p.ff.bufferRefCount == nil ||
		p.ff.bufferRef == nil || p.ff.bufferDefaultFree == 0 {
		return false, nil // injected test API without the buffer pool entry points
	}
	need := len(data) + inputPadding
	best := -1
	for i := range p.slots {
		s := &p.slots[i]
		if s.size < need || p.ff.bufferRefCount(s.base) != 1 {
			continue
		}
		if best < 0 || s.size < p.slots[best].size {
			best = i
		}
	}
	if best < 0 {
		if len(p.slots) >= maxPacketSlots {
			return false, nil
		}
		ptr := p.ff.malloc(uintptr(need))
		if ptr == nil {
			return false, nil
		}
		base := p.ff.bufferCreate(ptr, uintptr(need), p.ff.bufferDefaultFree, 0, 0)
		if base == 0 {
			p.ff.free(ptr)
			return false, nil
		}
		p.slots = append(p.slots, packetSlot{data: ptr, base: base, size: need})
		best = len(p.slots) - 1
	}
	s := &p.slots[best]
	ref := p.ff.bufferRef(s.base)
	if ref == 0 {
		return false, nil
	}
	// AVPacket.buf is its first field; abi_windows_amd64.go leaves it unnamed.
	*(*uintptr)(unsafe.Pointer(packet)) = ref
	packet.Data = s.data
	packet.Size = int32(len(data))
	packet.PTS = noPTS
	buf := unsafe.Slice(s.data, need)
	copy(buf, data)
	clear(buf[len(data):])
	return true, nil
}

// close drops the pool's references. FFmpeg's default buffer free callback
// releases each av_malloc'd buffer once its last reference goes away.
func (p *packetPool) close() {
	if p.ff != nil && p.ff.bufferUnref != nil {
		for i := range p.slots {
			if p.slots[i].base != 0 {
				p.ff.bufferUnref(&p.slots[i].base)
			}
		}
	}
	p.slots = nil
}
