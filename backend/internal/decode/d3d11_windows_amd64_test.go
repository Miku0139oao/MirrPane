package decode

import (
	"bytes"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

var (
	d3d11DLL              = syscall.NewLazyDLL("d3d11.dll")
	procD3D11CreateDevice = d3d11DLL.NewProc("D3D11CreateDevice")
)

func createTestD3D11Device(t testing.TB) (*comObject, *comObject) {
	t.Helper()
	const (
		driverTypeHardware      = 1
		createDeviceBGRASupport = 0x20
		d3d11SDKVersion         = 7
	)
	var dev, ctx *comObject
	var featureLevel uint32
	r1, _, _ := procD3D11CreateDevice.Call(
		0,
		driverTypeHardware,
		0,
		createDeviceBGRASupport,
		0,
		0,
		d3d11SDKVersion,
		uintptr(unsafe.Pointer(&dev)),
		uintptr(unsafe.Pointer(&featureLevel)),
		uintptr(unsafe.Pointer(&ctx)),
	)
	if hrFailed(r1) || dev == nil || ctx == nil {
		t.Skipf("hardware D3D11 device unavailable (HRESULT 0x%08x)", uint32(r1))
	}
	return dev, ctx
}

func openSharedTestTexture(t testing.TB, d *comObject, handle uintptr) *comObject {
	t.Helper()
	var texture *comObject
	hr, _, _ := syscall.SyscallN(
		d.method(vtblDeviceOpenSharedResource),
		uintptr(unsafe.Pointer(d)),
		handle,
		uintptr(unsafe.Pointer(&iidID3D11Texture2D)),
		uintptr(unsafe.Pointer(&texture)),
	)
	if hrFailed(hr) || texture == nil {
		t.Fatalf("consumer OpenSharedResource(0x%x) failed: HRESULT 0x%08x", handle, uint32(hr))
	}
	return texture
}

// TestD3D11VAConfigurationPresent requires the loaded FFmpeg build to offer the
// h264_d3d11va2 hardware configuration. The D3D11 zero-copy path needs the
// AV_PIX_FMT_D3D11 layout (HW_DEVICE_CTX, device type D3D11VA); a build that
// only ships the legacy h264_d3d11va (AV_PIX_FMT_D3D11VA_VLD) silently forces
// every frame through software decoding. The GPU test below skips when no
// adapter is usable, so without this check a decoder-less build would report
// success.
func TestD3D11VAConfigurationPresent(t *testing.T) {
	f, err := loadFFmpeg()
	if err != nil {
		t.Fatalf("load FFmpeg: %v", err)
	}
	codec := f.findDecoder(codecH264)
	if codec == 0 {
		t.Fatal("h264 decoder unavailable")
	}
	for i := int32(0); ; i++ {
		config := f.getHWConfig(codec, i)
		if config == nil {
			break
		}
		if config.Methods&hwDeviceContext != 0 && config.DeviceType == deviceD3D11VA {
			return
		}
	}
	t.Fatal("the FFmpeg build offers no D3D11VA (AV_PIX_FMT_D3D11) hwaccel; the runtime was built without h264_d3d11va2")
}

// TestDecoderD3D11ZeroCopyAndCrossDeviceImport exercises the full real-GPU
// D3D11VA -> ID3D11VideoProcessor -> DXGI shared handle -> cross-device
// OpenSharedResource + ReadbackSlotGPU path.
func TestDecoderD3D11ZeroCopyAndCrossDeviceImport(t *testing.T) {
	stream, err := os.ReadFile("testdata/sample.h264")
	if err != nil {
		t.Skipf("fixture missing: %v", err)
	}
	units := accessUnits(stream)
	if len(units) == 0 {
		t.Fatal("no access units in sample.h264")
	}

	d, err := NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer d.Close()

	swDec, err := NewDecoderWithOptions(Options{PreferHardware: false, ColorRange: "auto", ScaleFilter: "fast"})
	if err != nil {
		t.Fatalf("NewDecoderWithOptions(software): %v", err)
	}
	defer swDec.Close()

	consumerDev, consumerCtx := createTestD3D11Device(t)
	defer consumerCtx.release()
	defer consumerDev.release()

	consumerLUID, err := queryAdapterLUID(consumerDev)
	if err != nil {
		t.Fatalf("queryAdapterLUID(consumer): %v", err)
	}

	var (
		rendered     int
		totalConvert int64
		coldConvert  int64
		minConvert   int64 = 1 << 62
		maxConvert   int64
	)

	for _, u := range units {
		swImg, swErr := swDec.DecodeAccessUnit(u)
		if swErr != nil && !errors.Is(swErr, ErrNoFrame) {
			t.Fatalf("software DecodeAccessUnit: %v", swErr)
		}

		err := d.ReceiveAccessUnit(u, true)
		if errors.Is(err, ErrNoFrame) {
			continue
		}
		if err != nil {
			t.Fatalf("ReceiveAccessUnit: %v", err)
		}
		if !d.Hardware() {
			t.Skipf("D3D11VA unavailable on this adapter (%s)", d.Status())
		}
		if !d.CanRenderGPU() {
			t.Fatalf("CanRenderGPU() = false while Hardware() = true (status=%s)", d.Status())
		}
		if rendered == 0 {
			filter := d.options.ScaleFilter
			for _, explicit := range []string{"bilinear", "bicubic"} {
				d.options.ScaleFilter = explicit
				if d.CanRenderGPU() {
					t.Fatalf("explicit %s filter must use the CPU scaler", explicit)
				}
			}
			d.options.ScaleFilter = filter
		}

		slotIndex := rendered % gpuSlotCount
		surf, err := d.RenderFrameGPU(slotIndex)
		if err != nil {
			t.Fatalf("RenderFrameGPU(slot %d): %v", slotIndex, err)
		}
		if surf.SharedHandle == 0 {
			t.Fatal("RenderFrameGPU returned zero SharedHandle")
		}
		if surf.AdapterLUID == 0 {
			t.Fatal("RenderFrameGPU returned zero AdapterLUID")
		}
		if surf.AdapterLUID != consumerLUID {
			t.Fatalf("AdapterLUID = %#x, default consumer adapter = %#x", surf.AdapterLUID, consumerLUID)
		}
		if surf.Width != 320 || surf.Height != 240 {
			t.Fatalf("GPU surface size = %dx%d, want 320x240", surf.Width, surf.Height)
		}
		if surf.Timings.TransferNanos != 0 {
			t.Fatalf("TransferNanos = %d, want 0 in zero-copy mode", surf.Timings.TransferNanos)
		}
		if surf.Timings.ConvertNanos <= 0 {
			t.Fatalf("ConvertNanos = %d, want > 0", surf.Timings.ConvertNanos)
		}

		totalConvert += surf.Timings.ConvertNanos
		if rendered == 0 {
			coldConvert = surf.Timings.ConvertNanos
		}
		if surf.Timings.ConvertNanos < minConvert {
			minConvert = surf.Timings.ConvertNanos
		}
		if surf.Timings.ConvertNanos > maxConvert {
			maxConvert = surf.Timings.ConvertNanos
		}

		// Import the DXGI shared handle on a separate D3D11 device.
		importedTex := openSharedTestTexture(t, consumerDev, surf.SharedHandle)

		var importedDesc d3d11Texture2DDesc
		_, _, _ = syscall.SyscallN(
			importedTex.method(vtblTexture2DGetDesc),
			uintptr(unsafe.Pointer(importedTex)),
			uintptr(unsafe.Pointer(&importedDesc)),
		)
		if importedDesc.Width != 320 || importedDesc.Height != 240 || importedDesc.Format != dxgiFormatB8G8R8A8Typeless {
			importedTex.release()
			t.Fatalf("imported desc = %dx%d fmt=%d, want 320x240 fmt=%d",
				importedDesc.Width, importedDesc.Height, importedDesc.Format, dxgiFormatB8G8R8A8Typeless)
		}
		// The OBS plugin opens this handle with gs_texture_open_shared and
		// samples it through gs_effect_set_texture_srgb. OBS only builds the
		// sRGB shader resource view when the DXGI format maps to GS_BGRA, which
		// needs the TYPELESS format; a typed UNORM texture gives the plugin a
		// plain view and the picture is gamma-encoded twice (washed out).
		const (
			formatB8G8R8A8UnormSRGB = 91
			srvDimensionTexture2D   = 4
		)
		srgbViewDesc := struct {
			Format          uint32
			ViewDimension   uint32
			MostDetailedMip uint32
			MipLevels       uint32
		}{Format: formatB8G8R8A8UnormSRGB, ViewDimension: srvDimensionTexture2D, MipLevels: 0xffffffff}
		var srgbView *comObject
		r1, _, _ := syscall.SyscallN(
			consumerDev.method(vtblDeviceCreateShaderResourceView),
			uintptr(unsafe.Pointer(consumerDev)),
			uintptr(unsafe.Pointer(importedTex)),
			uintptr(unsafe.Pointer(&srgbViewDesc)),
			uintptr(unsafe.Pointer(&srgbView)),
		)
		if hrFailed(r1) || srgbView == nil {
			importedTex.release()
			t.Fatalf("consumer CreateShaderResourceView(B8G8R8A8_UNORM_SRGB) on the shared texture failed: 0x%08x", uint32(r1))
		}
		srgbView.release()

		// Verify cross-device pixel contents on the first rendered frame and compare
		// both ReadbackSlotGPU and CPU software sws_scale output.
		if rendered == 0 {
			sdesc := d3d11Texture2DDesc{
				Width:          320,
				Height:         240,
				MipLevels:      1,
				ArraySize:      1,
				Format:         dxgiFormatB8G8R8A8Unorm,
				SampleCount:    1,
				Usage:          d3d11UsageStaging,
				CPUAccessFlags: d3d11CPUAccessRead,
			}
			var staging *comObject
			r1, _, _ := syscall.SyscallN(
				consumerDev.method(vtblDeviceCreateTexture2D),
				uintptr(unsafe.Pointer(consumerDev)),
				uintptr(unsafe.Pointer(&sdesc)),
				0,
				uintptr(unsafe.Pointer(&staging)),
			)
			if hrFailed(r1) || staging == nil {
				importedTex.release()
				t.Fatalf("consumer CreateTexture2D(staging) failed: 0x%08x", uint32(r1))
			}
			_, _, _ = syscall.SyscallN(
				consumerCtx.method(vtblContextCopyResource),
				uintptr(unsafe.Pointer(consumerCtx)),
				uintptr(unsafe.Pointer(staging)),
				uintptr(unsafe.Pointer(importedTex)),
			)
			var mapped d3d11MappedSubresource
			r1, _, _ = syscall.SyscallN(
				consumerCtx.method(vtblContextMap),
				uintptr(unsafe.Pointer(consumerCtx)),
				uintptr(unsafe.Pointer(staging)),
				0,
				uintptr(d3d11MapRead),
				0,
				uintptr(unsafe.Pointer(&mapped)),
			)
			if hrFailed(r1) || mapped.PData == nil {
				staging.release()
				importedTex.release()
				t.Fatalf("consumer Map(staging) failed: 0x%08x", uint32(r1))
			}

			readbackImg, err := d.ReadbackSlotGPU(slotIndex)
			if err != nil {
				_, _, _ = syscall.SyscallN(consumerCtx.method(vtblContextUnmap), uintptr(unsafe.Pointer(consumerCtx)), uintptr(unsafe.Pointer(staging)), 0)
				staging.release()
				importedTex.release()
				t.Fatalf("ReadbackSlotGPU: %v", err)
			}

			var minB, maxB byte = 255, 0
			for y := 0; y < 240; y++ {
				srcPtr := unsafe.Add(mapped.PData, uintptr(y)*uintptr(mapped.RowPitch))
				bgraRow := unsafe.Slice((*byte)(srcPtr), 320*4)
				rgbaRow := readbackImg.Pixels[y*320*4 : (y+1)*320*4]
				for x := 0; x < 320*4; x += 4 {
					b, g, r, a := bgraRow[x], bgraRow[x+1], bgraRow[x+2], bgraRow[x+3]
					if a != 0xff {
						t.Fatalf("pixel (%d,%d) alpha = 0x%02x, want 0xff", x/4, y, a)
					}
					if b < minB {
						minB = b
					}
					if b > maxB {
						maxB = b
					}
					if rgbaRow[x] != r || rgbaRow[x+1] != g || rgbaRow[x+2] != b || rgbaRow[x+3] != 0xff {
						t.Fatalf("ReadbackSlotGPU swizzle mismatch at (%d,%d): got RGBA(%d,%d,%d,%d), consumer BGRA(%d,%d,%d,%d)",
							x/4, y, rgbaRow[x], rgbaRow[x+1], rgbaRow[x+2], rgbaRow[x+3], b, g, r, a)
					}
				}
			}
			_, _, _ = syscall.SyscallN(consumerCtx.method(vtblContextUnmap), uintptr(unsafe.Pointer(consumerCtx)), uintptr(unsafe.Pointer(staging)), 0)
			staging.release()

			if maxB-minB < 8 {
				importedTex.release()
				t.Fatalf("imported GPU frame looks uniform/blank: blue range %d..%d", minB, maxB)
			}

			// Verify color accuracy against CPU sws_scale (no swapped R/B or wrong range).
			if swImg != nil && len(swImg.Pixels) == len(readbackImg.Pixels) {
				var diffSum int64
				channels := 320 * 240 * 3
				for i := 0; i < len(swImg.Pixels); i += 4 {
					for c := 0; c < 3; c++ {
						d := int(readbackImg.Pixels[i+c]) - int(swImg.Pixels[i+c])
						if d < 0 {
							d = -d
						}
						diffSum += int64(d)
					}
				}
				mad := float64(diffSum) / float64(channels)
				t.Logf("GPU VideoProcessor vs CPU sws_scale mean abs RGB diff = %.2f / 255", mad)
				if mad > 12.0 {
					importedTex.release()
					t.Fatalf("GPU color conversion diverged from CPU sws_scale: MAD=%.2f", mad)
				}
			}
		}

		importedTex.release()
		rendered++
	}

	if rendered == 0 {
		t.Fatal("no frames rendered on GPU")
	}
	avgNanos := totalConvert / int64(rendered)
	t.Logf("GPU D3D11 zero-copy rendered %d frames: avg ConvertNanos=%d (%.3f ms), min=%d (%.3f ms), max=%d (%.3f ms)",
		rendered, avgNanos, float64(avgNanos)/1e6, minConvert, float64(minConvert)/1e6, maxConvert, float64(maxConvert)/1e6)
	if rendered > 1 {
		t.Logf("GPU D3D11 first frame %.3f ms, remaining-frame average %.3f ms",
			float64(coldConvert)/1e6, float64(totalConvert-coldConvert)/float64(rendered-1)/1e6)
	}
	lastSlot := (rendered - 1) % gpuSlotCount
	lastFrame, err := d.ReadbackSlotGPU(lastSlot)
	if err != nil {
		t.Fatalf("last GPU snapshot: %v", err)
	}
	d.rebuild(false)
	retained, err := d.ReadbackSlotGPU(lastSlot)
	if err != nil {
		t.Fatalf("GPU snapshot while waiting for first software frame: %v", err)
	}
	if !bytes.Equal(lastFrame.Pixels, retained.Pixels) {
		t.Fatal("rebuilding the decoder changed the still-published GPU frame")
	}
}

// TestD3D11PoolMacroblockCropAndRotation verifies GPU cropping when the decoded
// NV12 array texture is macroblock-aligned (320x256 -> visible 320x250 on
// non-zero array slice), immutability after reusing a logical slot, and rotation.
func TestD3D11PoolMacroblockCropAndRotation(t *testing.T) {
	dev, ctx := createTestD3D11Device(t)
	defer ctx.release()
	defer dev.release()

	pool := newD3D11Pool()
	defer pool.close()

	texLandscape := makeTestNV12Array(t, dev, ctx, 320, 256)
	defer texLandscape.release()

	pic := d3d11Picture{
		texture: texLandscape, arraySlice: 1,
		width: 320, height: 250, // cropped from 256 macroblock height
		matrix: matrixBT709,
	}
	surf1, err := pool.renderFrame(pic, 0)
	if err != nil {
		t.Fatalf("renderFrame(320x250 cropped from 320x256): %v", err)
	}
	if surf1.Width != 320 || surf1.Height != 250 {
		t.Fatalf("cropped surface = %dx%d, want 320x250", surf1.Width, surf1.Height)
	}
	img1, err := pool.readbackSlotRGBA(0)
	if err != nil {
		t.Fatalf("readbackSlotRGBA(0): %v", err)
	}
	if img1.Width != 320 || img1.Height != 250 {
		t.Fatalf("readback = %dx%d, want 320x250", img1.Width, img1.Height)
	}
	// At (64, 2) the NV12 fixture has Y=128, U=96, V=160. Compare the
	// actual video processor output against the BT.709 RGB reference.
	checkRGB := func(img Image, want [3]int) {
		t.Helper()
		pixel := img.Pixels[2*img.Stride+64*4:]
		for i, v := range want {
			if diff := int(pixel[i]) - v; diff < -4 || diff > 4 {
				t.Fatalf("BT.709 patch RGB = %v, want %v (tolerance 4)", pixel[:3], want)
			}
		}
	}
	checkRGB(img1, [3]int{188, 120, 63})

	// Keep a consumer device's reference open across a same-size slot reuse.
	// This models an in-flight draw that still reads the old shared resource.
	consumer := newD3D11Pool()
	consumer.device, consumer.context = createTestD3D11Device(t)
	defer consumer.close()
	consumer.slots[0] = d3d11SlotSurface{
		tex:   openSharedTestTexture(t, consumer.device, surf1.SharedHandle),
		width: 320, height: 250,
	}
	pic.fullRange = 1
	replacement, err := pool.renderFrame(pic, 0)
	if err != nil {
		t.Fatalf("renderFrame(replacing slot 0): %v", err)
	}
	if replacement.SharedHandle == surf1.SharedHandle {
		t.Fatal("slot reuse overwrote a shared texture still held by the consumer")
	}
	imgNew, err := pool.readbackSlotRGBA(0)
	if err != nil {
		t.Fatalf("readback new surface: %v", err)
	}
	if bytes.Equal(img1.Pixels, imgNew.Pixels) {
		t.Fatal("full-range conversion did not change the frame")
	}
	checkRGB(imgNew, [3]int{178, 119, 69})
	imgHeld, err := consumer.readbackSlotRGBA(0)
	if err != nil {
		t.Fatalf("consumer readback of held old surface: %v", err)
	}
	if !bytes.Equal(img1.Pixels, imgHeld.Pixels) {
		t.Fatal("held old texture pixels changed when its slot was reused")
	}

	// Simulate portrait rotation on the same slot 0 (256x320 -> visible 250x320).
	texPortrait := makeTestNV12Array(t, dev, ctx, 256, 320)
	defer texPortrait.release()
	pic.texture = texPortrait
	pic.width = 250
	pic.height = 320
	pic.fullRange = 0

	surf2, err := pool.renderFrame(pic, 0)
	if err != nil {
		t.Fatalf("renderFrame(250x320 rotated): %v", err)
	}
	if surf2.Width != 250 || surf2.Height != 320 {
		t.Fatalf("rotated surface = %dx%d, want 250x320", surf2.Width, surf2.Height)
	}

	// Recreate the FFmpeg device while slot zero is still published. A
	// newly arriving reader must be able to open it in this interval.
	old, err := pool.readbackSlotRGBA(0)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.ensureDevice(consumer.device); err != nil {
		t.Fatal(err)
	}
	openSharedTestTexture(t, consumer.device, surf2.SharedHandle).release()
	retained, err := pool.readbackSlotRGBA(0)
	if err != nil || !bytes.Equal(retained.Pixels, old.Pixels) {
		t.Fatalf("snapshot after device replacement changed: %v", err)
	}
}

// TestD3D11PoolRingSlotsAreIndependent checks the pool layout the frame sink
// relies on: the UI ring (pool slots 0..GPURingSlots-1) and the OBS ring
// (GPURingSlots..2*GPURingSlots-1) hold separate shared textures, so a CPU
// picture that releases one of the UI ring's pool slots leaves the OBS ring's
// still-advertised texture alive.
func TestD3D11PoolRingSlotsAreIndependent(t *testing.T) {
	dev, ctx := createTestD3D11Device(t)
	defer ctx.release()
	defer dev.release()
	pool := newD3D11Pool()
	defer pool.close()
	tex := makeTestNV12Array(t, dev, ctx, 320, 256)
	defer tex.release()
	pic := d3d11Picture{texture: tex, arraySlice: 1, width: 320, height: 240, matrix: matrixBT709}

	uiSurf, err := pool.renderFrame(pic, 0)
	if err != nil {
		t.Fatalf("renderFrame(UI slot 0): %v", err)
	}
	obsSurf, err := pool.renderFrame(pic, GPURingSlots)
	if err != nil {
		t.Fatalf("renderFrame(OBS slot 0): %v", err)
	}
	if uiSurf.SharedHandle == obsSurf.SharedHandle {
		t.Fatal("UI and OBS rings share one pool texture")
	}
	obsImg, err := pool.readbackSlotRGBA(GPURingSlots)
	if err != nil {
		t.Fatalf("readback OBS pool slot: %v", err)
	}

	// The UI ring falls back to CPU and releases its pool slot.
	pool.slots[0].tex.release()
	pool.slots[0] = d3d11SlotSurface{}

	// A reader that has not opened the OBS texture yet can still open it, and
	// the OBS pool slot reads back unchanged.
	openSharedTestTexture(t, dev, obsSurf.SharedHandle).release()
	after, err := pool.readbackSlotRGBA(GPURingSlots)
	if err != nil || !bytes.Equal(after.Pixels, obsImg.Pixels) {
		t.Fatalf("OBS pool slot changed after the UI slot was released: %v", err)
	}
	if _, err := pool.renderFrame(pic, 2*GPURingSlots-1); err != nil {
		t.Fatalf("renderFrame(last pool slot): %v", err)
	}
}

func makeTestNV12Array(t testing.TB, dev, ctx *comObject, width, height uint32) *comObject {
	t.Helper()
	const (
		bindDecoder                  = 0x200
		vtblContextUpdateSubresource = 48
	)
	desc := d3d11Texture2DDesc{
		Width:       width,
		Height:      height,
		MipLevels:   1,
		ArraySize:   2,
		Format:      dxgiFormatNV12,
		SampleCount: 1,
		Usage:       d3d11UsageDefault,
		BindFlags:   bindDecoder,
	}
	var tex *comObject
	r1, _, _ := syscall.SyscallN(
		dev.method(vtblDeviceCreateTexture2D),
		uintptr(unsafe.Pointer(dev)),
		uintptr(unsafe.Pointer(&desc)),
		0,
		uintptr(unsafe.Pointer(&tex)),
	)
	if hrFailed(r1) || tex == nil {
		t.Skipf("CreateTexture2D(NV12 decoder) unsupported: 0x%08x", uint32(r1))
	}
	lumaBytes := int(width * height)
	nv12 := make([]byte, lumaBytes*3/2)
	for i := range lumaBytes {
		nv12[i] = byte(64 + (i % 128))
	}
	for i := lumaBytes; i < len(nv12); i += 2 {
		nv12[i] = 96
		nv12[i+1] = 160
	}
	// Upload into array slice 1 (subresource 1 since MipLevels == 1).
	_, _, _ = syscall.SyscallN(
		ctx.method(vtblContextUpdateSubresource),
		uintptr(unsafe.Pointer(ctx)),
		uintptr(unsafe.Pointer(tex)),
		1,
		0,
		uintptr(unsafe.Pointer(&nv12[0])),
		uintptr(width),
		0,
	)
	return tex
}

func BenchmarkD3D11SharedTexture2K(b *testing.B) {
	dev, ctx := createTestD3D11Device(b)
	defer dev.release()
	defer ctx.release()
	pool := newD3D11Pool()
	defer pool.close()
	tex := makeTestNV12Array(b, dev, ctx, 2560, 1184)
	defer tex.release()
	pic := d3d11Picture{
		texture: tex, arraySlice: 1,
		width: 2560, height: 1178,
		matrix: matrixBT709,
	}
	consumerDev, consumerCtx := createTestD3D11Device(b)
	defer consumerDev.release()
	defer consumerCtx.release()
	for i := range gpuSlotCount {
		surface, err := pool.renderFrame(pic, i)
		if err != nil {
			b.Fatal(err)
		}
		openSharedTestTexture(b, consumerDev, surface.SharedHandle).release()
	}
	var convertNanos int64
	slot := 0
	for b.Loop() {
		surface, err := pool.renderFrame(pic, slot)
		if err != nil {
			b.Fatal(err)
		}
		openSharedTestTexture(b, consumerDev, surface.SharedHandle).release()
		convertNanos += surface.Timings.ConvertNanos
		slot = (slot + 1) % gpuSlotCount
	}
	b.ReportMetric(float64(convertNanos)/float64(b.N), "convert-ns/op")
}

// TestD3D11PoolSlotTexturesAlternate checks the per-slot texture cache: the
// first two renders into a slot use two different shared textures and the
// third reuses the first (the spare), so the last published texture is never
// the one being written.
func TestD3D11PoolSlotTexturesAlternate(t *testing.T) {
	dev, ctx := createTestD3D11Device(t)
	defer ctx.release()
	defer dev.release()
	pool := newD3D11Pool()
	defer pool.close()
	tex := makeTestNV12Array(t, dev, ctx, 320, 256)
	defer tex.release()
	pic := d3d11Picture{texture: tex, arraySlice: 1, width: 320, height: 240, matrix: matrixBT709}

	s1, err := pool.renderFrame(pic, 0)
	if err != nil {
		t.Fatalf("renderFrame 1: %v", err)
	}
	s2, err := pool.renderFrame(pic, 0)
	if err != nil {
		t.Fatalf("renderFrame 2: %v", err)
	}
	if s1.SharedHandle == s2.SharedHandle {
		t.Fatal("second render reused the texture that was just published")
	}
	s3, err := pool.renderFrame(pic, 0)
	if err != nil {
		t.Fatalf("renderFrame 3: %v", err)
	}
	if s3.SharedHandle != s1.SharedHandle {
		t.Fatalf("third render = %#x, want the cached spare %#x", s3.SharedHandle, s1.SharedHandle)
	}
	if pool.slots[0].sharedHandle != s3.SharedHandle || pool.spares[0].sharedHandle != s2.SharedHandle {
		t.Fatalf("slot cache state = current %#x spare %#x, want %#x / %#x",
			pool.slots[0].sharedHandle, pool.spares[0].sharedHandle, s3.SharedHandle, s2.SharedHandle)
	}
	// Another pool slot has its own textures.
	other, err := pool.renderFrame(pic, 1)
	if err != nil {
		t.Fatalf("renderFrame slot 1: %v", err)
	}
	if other.SharedHandle == s1.SharedHandle || other.SharedHandle == s2.SharedHandle {
		t.Fatal("slot 1 shares a texture with slot 0")
	}
}

// TestD3D11PoolCompletionPaths renders through the D3D11.4 fence completion
// when available and through the event query after the fence is dropped,
// checking both produce the expected picture.
func TestD3D11PoolCompletionPaths(t *testing.T) {
	dev, ctx := createTestD3D11Device(t)
	defer ctx.release()
	defer dev.release()
	pool := newD3D11Pool()
	defer pool.close()
	tex := makeTestNV12Array(t, dev, ctx, 320, 256)
	defer tex.release()
	pic := d3d11Picture{texture: tex, arraySlice: 1, width: 320, height: 240, matrix: matrixBT709}

	if _, err := pool.renderFrame(pic, 0); err != nil {
		t.Fatalf("renderFrame: %v", err)
	}
	fenceUsed := pool.fence != nil
	if fenceUsed {
		if _, err := pool.renderFrame(pic, 0); err != nil {
			t.Fatalf("renderFrame (second fence frame): %v", err)
		}
		if pool.fenceValue < 2 {
			t.Fatalf("fence value = %d, want at least 2", pool.fenceValue)
		}
		pool.dropFence()
	}
	if _, err := pool.renderFrame(pic, 0); err != nil {
		t.Fatalf("renderFrame (event query): %v", err)
	}
	if pool.fence != nil {
		t.Fatal("fence was recreated after dropFence")
	}
	img, err := pool.readbackSlotRGBA(0)
	if err != nil {
		t.Fatalf("readbackSlotRGBA: %v", err)
	}
	pixel := img.Pixels[2*img.Stride+64*4:]
	for i, want := range []int{188, 120, 63} {
		if diff := int(pixel[i]) - want; diff < -4 || diff > 4 {
			t.Fatalf("RGB = %v, want [188 120 63]", pixel[:3])
		}
	}
	t.Logf("D3D11.4 fence completion used: %v", fenceUsed)
}

// A GPU completion timeout is transient and only pauses zero-copy briefly,
// while hard errors escalate from one second to one minute; a success (delay
// zero) starts the escalation over.
func TestGPUBackoffDelay(t *testing.T) {
	if gpuTimeoutBackoff < 100*time.Millisecond || gpuTimeoutBackoff > 250*time.Millisecond {
		t.Fatalf("timeout backoff %v outside the short bounded range", gpuTimeoutBackoff)
	}
	for _, prev := range []time.Duration{0, time.Second, 30 * time.Second, time.Minute} {
		if got := gpuBackoffDelay(prev, true); got != gpuTimeoutBackoff {
			t.Fatalf("timeout after %v: delay = %v, want %v", prev, got, gpuTimeoutBackoff)
		}
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 32 * time.Second, time.Minute, time.Minute}
	prev := time.Duration(0)
	for i, w := range want {
		got := gpuBackoffDelay(prev, false)
		if got != w {
			t.Fatalf("hard error %d after %v: delay = %v, want %v", i, prev, got, w)
		}
		prev = got
	}
	// A successful render clears the delay, so the next hard error waits 1 s.
	if got := gpuBackoffDelay(0, false); got != time.Second {
		t.Fatalf("delay after success = %v, want %v", got, time.Second)
	}
}

// ReleaseGPUSlots frees every cached shared texture of both picture rings
// after a stream ends; ResetStream itself keeps the pool for the consumers
// that may still read the last handles.
func TestDecoderReleaseGPUSlots(t *testing.T) {
	stream, err := os.ReadFile("testdata/sample.h264")
	if err != nil {
		t.Skipf("fixture missing: %v", err)
	}
	units := accessUnits(stream)
	if len(units) == 0 {
		t.Fatal("no access units in sample.h264")
	}
	d, err := NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer d.Close()
	rendered := 0
	for _, u := range units {
		err := d.ReceiveAccessUnit(u, true)
		if errors.Is(err, ErrNoFrame) {
			continue
		}
		if err != nil {
			t.Fatalf("ReceiveAccessUnit: %v", err)
		}
		if !d.Hardware() {
			t.Skipf("D3D11VA unavailable on this adapter (%s)", d.Status())
		}
		if _, err := d.RenderFrameGPU(rendered % gpuSlotCount); err != nil {
			t.Fatalf("RenderFrameGPU(slot %d): %v", rendered%gpuSlotCount, err)
		}
		if _, err := d.RenderFrameGPU(GPURingSlots + rendered%GPURingSlots); err != nil {
			t.Fatalf("RenderFrameGPU(obs slot): %v", err)
		}
		rendered++
		if rendered == 2 {
			break
		}
	}
	if rendered < 2 || !d.HasGPUPool() {
		t.Fatalf("rendered %d pictures, pool=%v", rendered, d.HasGPUPool())
	}
	if err := d.ResetStream(); err != nil {
		t.Fatalf("ResetStream: %v", err)
	}
	if !d.HasGPUPool() {
		t.Fatal("ResetStream released the GPU pool before the consumers let go")
	}
	d.ReleaseGPUSlots()
	if d.HasGPUPool() {
		t.Fatal("ReleaseGPUSlots kept the GPU pool")
	}
}

func TestDownloadNV12RejectsOddSize(t *testing.T) {
	var dl d3d11Downloader
	var dummy comObject
	if _, _, err := dl.downloadNV12(d3d11Picture{texture: &dummy, width: 15, height: 16}, nil, nil, 16, 16); err == nil {
		t.Error("downloadNV12 accepted odd width")
	}
	if _, _, err := dl.downloadNV12(d3d11Picture{texture: &dummy, width: 16, height: 15}, nil, nil, 16, 16); err == nil {
		t.Error("downloadNV12 accepted odd height")
	}
}
