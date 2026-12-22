package decode

import (
	"bytes"
	"errors"
	"os"
	"testing"
	"unsafe"
)

// The video packet pool hands FFmpeg a reference to a reused av_malloc buffer
// and takes it back once FFmpeg releases the packet, so large access units no
// longer allocate through the NT heap's VirtualAlloc path on every frame.
func TestPacketPoolReusesBuffer(t *testing.T) {
	d, err := NewDecoderWithOptions(Options{PreferHardware: false, ColorRange: "auto", ScaleFilter: "fast"})
	if err != nil {
		t.Fatalf("NewDecoderWithOptions: %v", err)
	}
	defer d.Close()
	data := bytes.Repeat([]byte{0xAB}, 1<<20+17)
	used, err := d.packets.fill(d.packet, data)
	if err != nil || !used {
		t.Fatalf("first fill: used=%v err=%v", used, err)
	}
	first := d.packet.Data
	if got := unsafe.Slice(d.packet.Data, len(data)); !bytes.Equal(got, data) {
		t.Fatal("packet payload differs from input")
	}
	for i, b := range unsafe.Slice(d.packet.Data, len(data)+inputPadding)[len(data):] {
		if b != 0 {
			t.Fatalf("padding byte %d = %#x, want 0", i, b)
		}
	}

	// While another reference is outstanding the slot is not reused.
	held := d.ff.bufferRef(d.packets.slots[0].base)
	d.ff.packetUnref(d.packet)
	if used, err = d.packets.fill(d.packet, data); err != nil || !used {
		t.Fatalf("second fill: used=%v err=%v", used, err)
	}
	if len(d.packets.slots) != 2 || d.packet.Data == first {
		t.Fatalf("busy slot reused: slots=%d same=%v", len(d.packets.slots), d.packet.Data == first)
	}
	d.ff.packetUnref(d.packet)
	d.ff.bufferUnref(&held)

	// The idle slot is reused for the next packet, large or small.
	if used, err = d.packets.fill(d.packet, data); err != nil || !used || d.packet.Data != first {
		t.Fatalf("idle slot not reused: used=%v err=%v same=%v", used, err, d.packet.Data == first)
	}
	d.ff.packetUnref(d.packet)
	small := bytes.Repeat([]byte{0xCD}, 1024)
	if used, err = d.packets.fill(d.packet, small); err != nil || !used || d.packet.Data != first {
		t.Fatalf("small packet not reused: used=%v err=%v same=%v", used, err, d.packet.Data == first)
	}
	if got := unsafe.Slice(d.packet.Data, len(small)); !bytes.Equal(got, small) {
		t.Fatal("small packet payload differs from input")
	}
	d.ff.packetUnref(d.packet)
	if n := d.ff.bufferRefCount(d.packets.slots[0].base); n != 1 {
		t.Fatalf("idle slot refcount = %d, want 1", n)
	}
}

func TestDecoderUsesPacketPool(t *testing.T) {
	stream, err := os.ReadFile("testdata/sample.h264")
	if err != nil {
		t.Skipf("fixture missing: %v", err)
	}
	units := accessUnits(stream)
	d, err := NewDecoderWithOptions(Options{PreferHardware: false, ColorRange: "auto", ScaleFilter: "fast"})
	if err != nil {
		t.Fatalf("NewDecoderWithOptions: %v", err)
	}
	defer d.Close()
	pictures := 0
	for _, u := range units {
		err := d.ReceiveAccessUnit(u, false)
		if errors.Is(err, ErrNoFrame) {
			continue
		}
		if err != nil {
			t.Fatalf("ReceiveAccessUnit: %v", err)
		}
		pictures++
	}
	if pictures == 0 {
		t.Fatal("no picture decoded")
	}
	if n := len(d.packets.slots); n == 0 || n > maxPacketSlots {
		t.Fatalf("pool slots after %d pictures = %d", pictures, n)
	}
	for i := range d.packets.slots {
		if n := d.ff.bufferRefCount(d.packets.slots[i].base); n != 1 {
			t.Fatalf("slot %d refcount after decode = %d, want 1", i, n)
		}
	}
}
