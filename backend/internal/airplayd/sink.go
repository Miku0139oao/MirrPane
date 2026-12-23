package airplayd

import (
	"errors"
	"fmt"
	"image"
	"image/png"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/frames"
	"github.com/Miku0139oao/MirrPane/backend/internal/mirror"
	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
)

// frameSink owns everything a decoded picture touches: the H.264 decoder, the
// shared-memory section and the optional capture file.
//
// The mirror stream calls Handle from its own goroutine while shutdown runs on
// the main goroutine. Freeing the FFmpeg decoder or unmapping the section while
// a frame is in flight is a use-after-free — an access violation that dumps
// registers, not a Go panic — so every use and the close are serialised here.
type frameSink struct {
	mu     sync.RWMutex
	closed bool

	dec *decode.Decoder
	// A decoder opened in the background at startup (newLazyFrameSink): decErr
	// holds its open error, and decReady closes once dec or decErr is set.
	// Handle waits on it before decoding; it is nil for a ready decoder.
	decErr   error
	decReady chan struct{}
	pub      *frames.Publisher
	obs      *obsfeed.Publisher
	rec      *streamRecorder
	screen   *screenRecorder
	live     *liveOutput
	gate     *frames.ConsumerGate

	frames      atomic.Uint64
	width       atomic.Int64
	height      atomic.Int64
	hwMode      atomic.Bool
	haveMode    atomic.Bool
	errRate     rateLimiter
	zeroCopy    bool // most recently published picture, protected by mu
	decoderUsed bool

	// metrics is the rolling pipeline telemetry exposed by /api/state. It is
	// updated by Handle and read by Stats, so both take s.mu.
	metrics frameMetrics

	// gpuReleaseTimer frees the decoder's GPU shared textures (84–190 MiB for
	// the two picture rings at 1440p–4K) a grace period after a stream ends,
	// unless a new stream renders into the pool first. Protected by s.mu;
	// gpuReleaseGen invalidates a callback that raced with a cancel.
	gpuReleaseTimer *time.Timer
	gpuReleaseGen   uint64

	// obsGPUSurfaces remembers the two shared handles the decoder alternates
	// between for each OBS section slot. A third distinct handle for a slot
	// means the decoder replaced that slot's shared textures (for example after
	// recreating its D3D11 device), so the plugin is told to flush its texture
	// cache. Protected by s.mu.
	obsGPUSurfaces [obsfeed.SlotCount][2]uint64
}

// gpuReleaseGrace is how long the GPU pool outlives a stream: the OBS plugin
// may still be finishing a read of the last shared handle when ResetStream
// clears the mailbox. Tests shorten it.
var gpuReleaseGrace = 2 * time.Second

// frameMetrics keeps the last frames.StatsWindow samples of the pipeline
// stages. Durations are milliseconds; fps is derived from the frame interval.
type frameMetrics struct {
	fps      frames.RollingStats
	decode   frames.RollingStats
	download frames.RollingStats
	convert  frames.RollingStats
	publish  frames.RollingStats

	lastFrame time.Time
	haveFrame bool
}

// record adds one decoded picture's timings to the windows.
func (m *frameMetrics) record(decodeTime time.Duration, timings decode.DecodeTimings, publishNanos int64) {
	now := time.Now()
	if m.haveFrame {
		m.fps.Add(float64(now.Sub(m.lastFrame)) / float64(time.Millisecond))
	}
	m.lastFrame = now
	m.haveFrame = true

	m.decode.Add(float64(decodeTime) / float64(time.Millisecond))
	m.download.Add(float64(timings.TransferNanos) / 1e6)
	m.convert.Add(float64(timings.ConvertNanos) / 1e6)
	m.publish.Add(float64(publishNanos) / 1e6)
}

// SinkStats is the aggregated pipeline telemetry in one snapshot.
type SinkStats struct {
	GPUZeroCopy     bool
	FPS             float64
	DecodeAvgMs     float64
	DecodeP95Ms     float64
	DownloadAvgMs   float64
	DownloadP95Ms   float64
	ConvertAvgMs    float64
	ConvertP95Ms    float64
	PublishAvgMs    float64
	PublishP95Ms    float64
	LagFrames       uint64
	ConsumerAgeMs   float64
	ConsumerAdopted uint64
	Published       uint64
	RawDropped      uint64
}

func newFrameSink(dec *decode.Decoder, pub *frames.Publisher, rec *streamRecorder, screen *screenRecorder, live *liveOutput, obs *obsfeed.Publisher) *frameSink {
	if pub != nil {
		pub.ClearPicture()
	}
	return &frameSink{dec: dec, pub: pub, obs: obs, rec: rec, screen: screen, live: live, gate: frames.DefaultConsumerGate()}
}

// newLazyFrameSink creates a frame sink whose decoder opens in the background
// while the API listener and mDNS advertising come up: creating the D3D11VA
// decoder takes about a third of a second in a fresh process and nothing needs
// it until the first access unit arrives. open runs on its own goroutine;
// Handle waits for it, and WaitDecoder reports its outcome to the caller.
func newLazyFrameSink(open func() (*decode.Decoder, error), pub *frames.Publisher, rec *streamRecorder, screen *screenRecorder, live *liveOutput, obs *obsfeed.Publisher) *frameSink {
	s := newFrameSink(nil, pub, rec, screen, live, obs)
	s.decReady = make(chan struct{})
	go func() {
		dec, err := open()
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			if dec != nil {
				dec.Close()
			}
			close(s.decReady)
			return
		}
		s.dec, s.decErr = dec, err
		s.mu.Unlock()
		close(s.decReady)
	}()
	return s
}

// WaitDecoder blocks until the background decoder open started by
// newLazyFrameSink finishes and reports its error. A sink built with a ready
// decoder returns nil at once.
func (s *frameSink) WaitDecoder() error {
	if s.decReady == nil {
		return nil
	}
	<-s.decReady
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.decErr
}

// ObsPluginActive reports whether the MirrPane OBS plugin is attached and
// rendering the published pictures.
func (s *frameSink) ObsPluginActive() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.closed && s.obs != nil && s.obs.ConsumerActive()
}

// VirtualCameraActive reports whether the MirrPane DirectShow virtual camera
// is attached and pulling the published pictures.
func (s *frameSink) VirtualCameraActive() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.closed && s.obs != nil && s.obs.VCamActive()
}

// ResetStream runs at a media ownership boundary, serialized with Handle and
// snapshotPicture. No picture is available until the new owner publishes one.
// An open recording belongs to the old stream (its H.264 configuration and
// timeline do not carry over), so it ends here and the cached stream
// configuration is dropped.
func (s *frameSink) ResetStream() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.screen != nil {
		s.screen.ResetStream()
	}
	if s.live != nil {
		s.live.ResetStream()
	}
	if s.pub != nil {
		s.pub.ClearPicture()
	}
	if s.obs != nil {
		s.obs.ResetStream()
	}
	s.gate = frames.DefaultConsumerGate()
	s.metrics = frameMetrics{}
	s.frames.Store(0)
	s.width.Store(0)
	s.height.Store(0)
	s.haveMode.Store(false)
	s.zeroCopy = false
	if s.decoderUsed {
		err := s.dec.ResetStream()
		s.decoderUsed = err != nil
		if err != nil {
			log.Printf("decode: reset stream: %v", err)
		}
	}
	// The stream that owned the GPU shared textures has ended: free the pool
	// after a short grace so the OBS plugin can finish reading its last handle.
	if s.dec != nil && s.dec.HasGPUPool() {
		s.scheduleGPUReleaseLocked()
	}
}

// scheduleGPUReleaseLocked arms the release of the decoder's GPU shared
// textures after gpuReleaseGrace. The caller holds s.mu.
func (s *frameSink) scheduleGPUReleaseLocked() {
	s.gpuReleaseGen++
	gen := s.gpuReleaseGen
	if s.gpuReleaseTimer != nil {
		s.gpuReleaseTimer.Stop()
	}
	s.gpuReleaseTimer = time.AfterFunc(gpuReleaseGrace, func() { s.releaseIdleGPU(gen) })
}

// releaseIdleGPU frees the GPU pool once the grace period passed without a new
// stream rendering into it.
func (s *frameSink) releaseIdleGPU(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gpuReleaseGen != gen || s.closed || s.dec == nil {
		return
	}
	s.gpuReleaseTimer = nil
	s.dec.ReleaseGPUSlots()
	// The OBS plugin caches opened shared textures by handle; releasing the
	// pool frees handles that Windows may recycle for new textures.
	s.obs.BumpTextureEpoch()
}

// cancelGPUReleaseLocked stops a pending GPU pool release: a new stream is
// rendering into the pool again. The caller holds s.mu.
func (s *frameSink) cancelGPUReleaseLocked() {
	s.gpuReleaseGen++
	if s.gpuReleaseTimer != nil {
		s.gpuReleaseTimer.Stop()
		s.gpuReleaseTimer = nil
	}
}

// Handle decodes one access unit and, when a consumer is rendering, publishes
// it. It reports whether a picture was produced.
//
// Every access unit is decoded: P and B frames are references, so skipping any
// of them would corrupt everything after. Only the GPU download, the colour
// conversion and the publish are gated on consumer liveness — that is the work
// that is wasted when the window is minimised or its raster thread has stalled.
func (s *frameSink) Handle(f *mirror.Frame) bool {
	if s.decReady != nil {
		// Wait for the background decoder open outside s.mu, so Close and
		// ResetStream are not held up by it.
		<-s.decReady
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.dec == nil {
		// A nil decoder means the startup open failed (reported by the caller).
		return false
	}
	if s.pub != nil {
		// Liveness includes access units that do not yield a picture, so a
		// decoder that is waiting for a keyframe is visible in the heartbeat.
		s.pub.Heartbeat()
	}
	if s.obs != nil {
		s.obs.Heartbeat()
	}

	s.rec.Write(f.Data, f.Valid)
	if s.screen != nil {
		s.screen.WriteVideo(f.Data, f.Valid)
	}
	if s.live != nil {
		s.live.WriteVideo(f.Data, f.Valid)
	}
	if !f.Valid {
		return false
	}

	// Decide before decoding so the decoder can skip the download and
	// conversion in the same call, without ever skipping the decode.
	// The UI window, the OBS plugin and the DirectShow virtual camera are
	// independent consumers: the picture is produced when any one is live.
	uiLive := s.pub != nil && s.gate.Allow(s.pub.ConsumerStats())
	vcamActive := s.obs != nil && s.obs.VCamActive()
	pluginActive := s.obs != nil && s.obs.ConsumerActive()
	obsLive := pluginActive || vcamActive
	live := uiLive || obsLive
	// When the virtual camera is the only OBS-section consumer and stamped a
	// request word, the producer builds the picture it negotiated (scaled and
	// letterboxed NV12) so the filter only copies or re-packs it. With the OBS
	// plugin attached too the section keeps its RGBA/GPU picture and the
	// camera falls back to reading RGBA. An older filter leaves the request
	// word zero and gets RGBA as before.
	var vcamReq obsfeed.VCamRequest
	vcamNV12 := false
	if vcamActive && !pluginActive {
		if req, ok := s.obs.VCamRequest(); ok {
			vcamReq, vcamNV12 = req, true
		}
	}

	decodeStart := time.Now()
	s.decoderUsed = true
	err := s.dec.ReceiveAccessUnit(f.Data, live)
	decodeTime := time.Since(decodeStart)
	if err != nil {
		if uiLive {
			// The probe (or a full-rate picture) produced no frame: return the
			// slot in the probe schedule instead of wasting the interval.
			s.gate.Published(false)
		}
		s.refreshMode(false)
		if err != decode.ErrNoFrame {
			s.errRate.printf("decode: %v", err)
		}
		return false
	}

	width, height := s.dec.FrameSize()
	if width <= 0 || height <= 0 {
		if uiLive {
			s.gate.Published(false)
		}
		return false
	}
	if vcamNV12 && (width%2 != 0 || height%2 != 0) {
		// The NV12 scaler works on even 4:2:0 dimensions. An odd decoded
		// picture falls back to the CPU RGBA picture, which the filter scales
		// itself as before.
		vcamNV12 = false
	}
	s.width.Store(int64(width))
	s.height.Store(int64(height))

	// An encoding recording or live stream consumes the decoded picture in
	// system memory (NV12 after a hardware download, or the software decoder's
	// YUV420P). Feed it before the publish path consumes the frame; the
	// download is shared with CopyImageTo below, so the picture is not
	// transferred twice.
	wantScreen := s.screen != nil && s.screen.WantsPictures()
	wantLive := s.live != nil && s.live.WantsPictures()
	if wantScreen || wantLive {
		if frame, err := s.dec.EncoderFrame(); err == nil {
			if wantScreen {
				s.screen.WritePicture(frame)
			}
			if wantLive {
				s.live.WritePicture(frame)
			}
		} else {
			s.errRate.printf("video: recorder frame: %v", err)
		}
	}

	if !live {
		s.countPicture(width, height)
		s.refreshMode(true)
		return true
	}

	// Render straight into the published slot: no heap frame and no second copy
	// of the whole picture. The UI section takes NV12 planes, so the GPU
	// renderer converts them while sampling.
	var uiClaim *frames.Claim
	if uiLive {
		c, err := s.pub.AcquireNV12(width, height)
		if err == nil {
			uiClaim = c
		} else if !errors.Is(err, frames.ErrNoSlot) {
			s.errRate.printf("video: publish: %v", err)
		}
	}
	var obsClaim *obsfeed.Claim
	if obsLive {
		var c *obsfeed.Claim
		var err error
		if vcamNV12 {
			c, err = s.obs.AcquireNV12(vcamReq.Width, vcamReq.Height)
		} else {
			c, err = s.obs.Acquire(width, height)
		}
		if err == nil {
			obsClaim = c
		} else if !errors.Is(err, obsfeed.ErrNoSlot) {
			s.errRate.printf("video: obs publish: %v", err)
		}
	}
	if uiClaim == nil && obsClaim == nil {
		if uiLive {
			s.gate.Published(false)
		}
		s.refreshMode(true)
		return false
	}
	// Prefer GPU-only NV12 -> shared BGRA8888 texture conversion when D3D11VA
	// is active and the UI consumer accepts DXGI shared handles. The OBS
	// section carries CPU pixels, so a live OBS plugin takes the readback
	// path instead. If the GPU video processor fails or the UI reports
	// cross-adapter incompatibility, fall straight through to the CPU readback
	// on the same decoded frame.
	if uiClaim != nil && obsClaim == nil && s.pub.ConsumerAllowsGPUShare() && s.dec.CanRenderGPU() {
		s.cancelGPUReleaseLocked()
		surf, gpuErr := s.dec.RenderFrameGPU(uiClaim.Index())
		if gpuErr == nil {
			uiClaim.CommitGPU(surf.SharedHandle, surf.AdapterLUID)
			s.zeroCopy = true
			s.gate.Published(true)
			s.countPicture(width, height)
			s.refreshMode(true)
			s.metrics.record(decodeTime, surf.Timings, s.pub.LastPublishNanos())
			return true
		}
		s.errRate.printf("video: gpu zero-copy unavailable (%v); falling back to CPU readback", gpuErr)
	}
	// OBS plugin GPU zero-copy: the plugin accepts DXGI shared textures and
	// D3D11VA is active, so convert NV12 straight into a shared BGRA texture
	// the plugin samples with no CPU copy. The decoded picture stays available
	// for the UI download below, so the plugin keeps the GPU path while the
	// MirrPane window is visible too. The OBS ring uses its own pool range
	// (GPURingSlots..2*GPURingSlots) so the UI ring's CPU fallbacks never
	// release a texture this ring still advertises.
	// The virtual camera reads CPU RGBA pictures, so while it is attached the
	// OBS section always carries CPU RGBA (the OBS plugin falls back to the
	// CPU path on its own when it sees an RGBA slot).
	obsGPURendered := false
	if obsClaim != nil && !vcamActive && s.obs.ConsumerStats().WantGPU && s.dec.CanRenderGPU() {
		s.cancelGPUReleaseLocked()
		surf, gpuErr := s.dec.RenderFrameGPU(obsGPUSlot(obsClaim.Index()))
		if gpuErr == nil {
			obsClaim.CommitGPU(surf.SharedHandle, surf.AdapterLUID)
			if s.noteOBSGPUSurface(obsClaim.Index(), uint64(surf.SharedHandle)) {
				// The decoder replaced this slot's shared textures (for example
				// after recreating its D3D11 device): the plugin's cached opens
				// may refer to released handles.
				s.obs.BumpTextureEpoch()
			}
			obsGPURendered = true
			s.zeroCopy = true
			if uiClaim == nil {
				s.countPicture(width, height)
				s.refreshMode(true)
				s.metrics.record(decodeTime, surf.Timings, s.obs.LastPublishNanos())
				return true
			}
		} else {
			s.errRate.printf("video: obs gpu zero-copy unavailable (%v); falling back to CPU readback", gpuErr)
		}
	}
	// CPU readback. The UI slot carries NV12 planes, which the UI's GPU
	// renderer converts to RGB while sampling: the download copies the
	// decoder's planes with no colour conversion and a third less data than
	// RGBA. A virtual camera that negotiated NV12 gets its own pre-scaled,
	// letterboxed NV12 picture (scaled by swscale from the decoder's planes,
	// or from the UI planes when the window is visible too). The OBS plugin's
	// CPU path carries RGBA, converted from the same NV12 planes when both
	// consumers are live.
	var timings decode.DecodeTimings
	var color yuv.Color
	fit := obsfeed.Rect{}
	if vcamNV12 && obsClaim != nil {
		fit = obsfeed.FitRect(width, height, vcamReq.Width, vcamReq.Height)
	}
	// uiComplete marks a UI slot that was filled before the virtual camera's
	// scaling step failed: the UI picture is still published on its own.
	uiComplete := false
	switch {
	case obsClaim != nil && vcamNV12 && uiClaim != nil:
		timings, color, err = s.dec.CopyNV12To(uiClaim.Pixels(), uiClaim.UV(), uiClaim.Stride(), uiClaim.Stride())
		if err == nil {
			uiComplete = true
			var scaleTimings decode.DecodeTimings
			scaleTimings, err = s.dec.ScaleNV12Planes(obsClaim.Pixels(), vcamReq.Width, vcamReq.Height,
				fit.X, fit.Y, fit.W, fit.H, uiClaim.Pixels(), uiClaim.UV(), width, height,
				uiClaim.Stride(), uiClaim.Stride(), color)
			timings.ConvertNanos += scaleTimings.ConvertNanos
		}
	case obsClaim != nil && vcamNV12:
		timings, err = s.dec.ScaleNV12To(obsClaim.Pixels(), vcamReq.Width, vcamReq.Height,
			fit.X, fit.Y, fit.W, fit.H)
	case uiClaim != nil:
		timings, color, err = s.dec.CopyNV12To(uiClaim.Pixels(), uiClaim.UV(), uiClaim.Stride(), uiClaim.Stride())
	default:
		timings, err = s.dec.CopyImageTo(obsClaim.Pixels(), obsClaim.Stride())
	}
	if err != nil {
		if uiComplete {
			// The UI slot is complete and does not depend on the camera's
			// scaler: publish it and drop only the camera's slot.
			obsClaim.Cancel()
			s.dec.ReleaseGPUSlot(uiClaim.Index())
			uiClaim.CommitNV12(color)
			s.zeroCopy = false
			s.gate.Published(true)
			s.countPicture(width, height)
			s.refreshMode(true)
			s.errRate.printf("video: convert for virtual camera: %v", err)
			s.metrics.record(decodeTime, timings, s.pub.LastPublishNanos())
			return true
		}
		uiClaim.Cancel()
		obsClaim.Cancel() // no-op when the OBS slot was already committed as GPU
		if uiLive {
			s.gate.Published(false)
		}
		s.errRate.printf("video: convert: %v", err)
		s.refreshMode(true)
		if obsGPURendered {
			// The OBS plugin already received this picture as a GPU slot.
			s.countPicture(width, height)
			return true
		}
		return false
	}
	if uiClaim != nil && obsClaim != nil && !obsGPURendered && !vcamNV12 {
		if _, convErr := s.dec.NV12ToRGBA(uiClaim.Pixels(), uiClaim.UV(), width, height,
			uiClaim.Stride(), uiClaim.Stride(), color, obsClaim.Pixels(), obsClaim.Stride()); convErr != nil {
			uiClaim.Cancel()
			obsClaim.Cancel()
			s.gate.Published(false)
			s.errRate.printf("video: convert for OBS: %v", convErr)
			s.refreshMode(true)
			return false
		}
	}
	if uiClaim != nil {
		s.dec.ReleaseGPUSlot(uiClaim.Index())
		uiClaim.CommitNV12(color)
	}
	if obsClaim != nil && !obsGPURendered {
		// The CPU picture replaces whatever GPU pool texture this ring's slot
		// index held (an OBS plugin holding the shared texture keeps its own
		// reference). The plugin caches opened shared textures by handle, so
		// tell it the released handles are gone once the CPU picture is out.
		releasedGPU := s.dec.HasGPUPool()
		if releasedGPU {
			s.dec.ReleaseGPUSlot(obsGPUSlot(obsClaim.Index()))
		}
		if vcamNV12 {
			obsClaim.CommitNV12(obsfeed.NV12ColorBT709Studio)
		} else {
			obsClaim.Commit()
		}
		if releasedGPU {
			s.obs.BumpTextureEpoch()
		}
	}
	s.zeroCopy = false
	if uiLive {
		s.gate.Published(true)
	}
	s.countPicture(width, height)
	// Conversion may have triggered a hardware fallback, so report the mode
	// only after the picture was produced.
	s.refreshMode(true)
	publishNanos := s.obs.LastPublishNanos()
	if uiClaim != nil {
		publishNanos = s.pub.LastPublishNanos()
	}
	s.metrics.record(decodeTime, timings, publishNanos)
	return true
}

// obsGPUSlot maps an OBS section slot index to its slot in the decoder's GPU
// pool. The UI ring owns the first GPURingSlots pool slots, the OBS ring the
// next GPURingSlots.
func obsGPUSlot(index int) int { return index + decode.GPURingSlots }

// noteOBSGPUSurface records the shared handle rendered into an OBS section
// slot and reports whether the decoder replaced that slot's textures. The
// decoder alternates between two shared textures per pool slot, so a third
// distinct handle means the previously published ones were released. The
// caller holds s.mu.
func (s *frameSink) noteOBSGPUSurface(slot int, handle uint64) bool {
	if slot < 0 || slot >= obsfeed.SlotCount || handle == 0 {
		return false
	}
	pair := &s.obsGPUSurfaces[slot]
	if pair[0] == handle || pair[1] == handle {
		return false
	}
	replaced := pair[0] != 0 && pair[1] != 0
	pair[1] = pair[0]
	pair[0] = handle
	return replaced
}

// countPicture updates the picture counter and logs the first frame.
func (s *frameSink) countPicture(width, height int) {
	if s.frames.Add(1) != 1 {
		return
	}
	mode := "software"
	if s.dec.Hardware() {
		if s.zeroCopy {
			mode = "D3D11VA (zero-copy)"
		} else {
			mode = "D3D11VA"
		}
	}
	log.Printf("decode: first picture %dx%d, %s (%d bytes per frame in the UI section)",
		width, height, mode, width*height*3/2)
}

// refreshMode publishes the decoder mode for /api/state. Before the first
// decoded picture it stays empty; afterwards it follows fallbacks immediately.
func (s *frameSink) refreshMode(decoded bool) {
	if !decoded && !s.haveMode.Load() {
		return
	}
	s.hwMode.Store(s.dec.Hardware())
	s.haveMode.Store(true)
}

// Mode reports "D3D11VA", "software", or "" before the first decoded picture.
func (s *frameSink) Mode() string {
	if !s.haveMode.Load() {
		return ""
	}
	if s.hwMode.Load() {
		return "D3D11VA"
	}
	return "software"
}

// SnapshotPNG saves the most recent picture to a uniquely created file.
// A GPU picture is read back on demand. The producer lock is released before
// PNG encoding and disk I/O.
func (s *frameSink) SnapshotPNG(dir string) (string, error) {
	rgba, err := s.snapshotPicture()
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "MirrPane-"+time.Now().Format("20060102-150405")+"-*.png")
	if err != nil {
		return "", err
	}
	encodeErr := png.Encode(f, rgba)
	if err := errors.Join(encodeErr, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (s *frameSink) snapshotPicture() (*image.RGBA, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.pub == nil {
		return nil, errors.New("no active decoder")
	}
	slot, format, ok := s.pub.LatestSlot()
	if !ok {
		return nil, errors.New("no picture available yet")
	}
	if format == frames.FormatDXGIBGRA {
		if s.dec == nil {
			return nil, errors.New("no active decoder")
		}
		pic, err := s.dec.ReadbackSlotGPU(slot)
		if err != nil {
			return nil, err
		}
		return &image.RGBA{Pix: pic.Pixels, Stride: pic.Stride, Rect: image.Rect(0, 0, pic.Width, pic.Height)}, nil
	}
	pic, ok := s.pub.Latest()
	if !ok {
		return nil, errors.New("no picture available yet")
	}
	if pic.Format == frames.FormatNV12 {
		// Convert the planes the way the UI's GPU renderer does, so the
		// screenshot shows what is on screen.
		rgba := yuv.NV12ToRGBA(nil, pic.Pixels, pic.UV, pic.Width, pic.Height, pic.Stride, pic.Stride, pic.Color)
		return &image.RGBA{Pix: rgba, Stride: pic.Width * 4, Rect: image.Rect(0, 0, pic.Width, pic.Height)}, nil
	}
	return &image.RGBA{Pix: pic.Pixels, Stride: pic.Stride, Rect: image.Rect(0, 0, pic.Width, pic.Height)}, nil
}

// Size reports the most recent picture size, or zero before the first frame.
func (s *frameSink) Size() (int, int) {
	return int(s.width.Load()), int(s.height.Load())
}

// Frames reports how many pictures have been produced.
func (s *frameSink) Frames() uint64 { return s.frames.Load() }

// Dropped reports pictures the writer could not publish because every slot was
// held. It is not the producer→consumer lag: use Stats().LagFrames for frames
// that were published but never adopted (expected while the window is hidden).
func (s *frameSink) Dropped() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.pub == nil {
		return 0
	}
	return s.pub.ConsumerStats().RawDropped
}

// Stats reports the rolling pipeline telemetry and the consumer's progress. It
// takes the same lock as Handle, so the numbers are a consistent snapshot.
func (s *frameSink) Stats() SinkStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := &s.metrics
	out := SinkStats{
		GPUZeroCopy:   s.zeroCopy,
		FPS:           m.fpsValue(),
		DecodeAvgMs:   m.decode.Mean(),
		DecodeP95Ms:   m.decode.P95(),
		DownloadAvgMs: m.download.Mean(),
		DownloadP95Ms: m.download.P95(),
		ConvertAvgMs:  m.convert.Mean(),
		ConvertP95Ms:  m.convert.P95(),
		PublishAvgMs:  m.publish.Mean(),
		PublishP95Ms:  m.publish.P95(),
	}
	if s.pub != nil {
		consumer := s.pub.ConsumerStats()
		out.LagFrames = consumer.LagFrames
		out.ConsumerAdopted = consumer.Adopted
		out.Published = consumer.Published
		out.RawDropped = consumer.RawDropped
		out.ConsumerAgeMs = float64(consumer.ConsumerAgeNanos) / 1e6
	}
	return out
}

// fpsValue converts the mean interval between pictures into frames per second.
func (m *frameMetrics) fpsValue() float64 {
	mean := m.fps.Mean()
	if mean <= 0 {
		return 0
	}
	return 1000 / mean
}

// Close waits for any in-flight frame to finish, then releases everything. A
// frame that arrives afterwards is dropped rather than touching freed memory.
func (s *frameSink) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.cancelGPUReleaseLocked()
	if s.dec != nil {
		s.dec.Close()
	}
	if s.pub != nil {
		s.pub.Close()
	}
	if s.obs != nil {
		s.obs.ClearPicture()
		// Close dropped the decoder's GPU pool with it.
		s.obs.BumpTextureEpoch()
	}
	if s.rec != nil {
		s.rec.Close()
	}
}

// rateLimiter prints a message only when it differs from the last one, so a
// corrupt stream that repeats one error every frame cannot flood the log.
type rateLimiter struct {
	mu   sync.Mutex
	last string
}

func (r *rateLimiter) printf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.mu.Lock()
	seen := r.last == msg
	r.last = msg
	r.mu.Unlock()
	if !seen {
		log.Print(msg)
	}
}
