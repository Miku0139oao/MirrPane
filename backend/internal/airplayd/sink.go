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
	// vcam is the dedicated virtual-camera section (`Local\MirrPaneVCam`,
	// nil when the receiver could not create it). The OBS section keeps the
	// legacy virtual-camera words for older filters.
	vcam   *obsfeed.Publisher
	rec    *streamRecorder
	screen *screenRecorder
	live   *liveOutput
	gate   *frames.ConsumerGate

	// nv12Scratch holds the source-size NV12 planes when two CPU outputs need
	// them and no UI slot is available to carry them. Protected by mu.
	nv12Scratch []byte

	frames      atomic.Uint64
	width       atomic.Int64
	height      atomic.Int64
	hwMode      atomic.Bool
	haveMode    atomic.Bool
	errRate     rateLimiter
	zeroCopy    bool // most recently published picture, protected by mu
	decoderUsed bool

	// metrics is the rolling pipeline telemetry exposed by state. It is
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

func newFrameSink(dec *decode.Decoder, pub *frames.Publisher, rec *streamRecorder, screen *screenRecorder, live *liveOutput, obs, vcam *obsfeed.Publisher) *frameSink {
	if pub != nil {
		pub.ClearPicture()
	}
	return &frameSink{dec: dec, pub: pub, obs: obs, vcam: vcam, rec: rec, screen: screen, live: live, gate: frames.DefaultConsumerGate()}
}

// newLazyFrameSink creates a frame sink whose decoder opens in the background
// while the control surface and mDNS advertising come up: creating the D3D11VA
// decoder takes about a third of a second in a fresh process and nothing needs
// it until the first access unit arrives. open runs on its own goroutine;
// Handle waits for it, and WaitDecoder reports its outcome to the caller.
func newLazyFrameSink(open func() (*decode.Decoder, error), pub *frames.Publisher, rec *streamRecorder, screen *screenRecorder, live *liveOutput, obs, vcam *obsfeed.Publisher) *frameSink {
	s := newFrameSink(nil, pub, rec, screen, live, obs, vcam)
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
// is attached and pulling published pictures, through its dedicated section
// or (an older filter, or one that opened before the receiver created it)
// through the legacy OBS-section words.
func (s *frameSink) VirtualCameraActive() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return false
	}
	return (s.vcam != nil && s.vcam.VCamActive()) || (s.obs != nil && s.obs.VCamActive())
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
	if s.vcam != nil {
		s.vcam.ResetStream()
	}
	s.gate = frames.DefaultConsumerGate()
	s.metrics = frameMetrics{}
	s.frames.Store(0)
	s.width.Store(0)
	s.height.Store(0)
	s.haveMode.Store(false)
	s.zeroCopy = false
	s.nv12Scratch = nil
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
	if s.vcam != nil {
		s.vcam.Heartbeat()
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
	//
	// A camera attached to the dedicated section is a consumer of its own and
	// never blocks the OBS section: the plugin keeps its GPU zero-copy path
	// while the camera gets its requested NV12 picture from s.vcam. A camera
	// still reading the OBS section (an older filter, or one that opened
	// before the receiver created the dedicated section) is the legacy path:
	// it shares the OBS section, so with the OBS plugin attached too the
	// section stays on CPU RGBA for both.
	uiLive := s.pub != nil && s.gate.Allow(s.pub.ConsumerStats())
	pluginActive := s.obs != nil && s.obs.ConsumerActive()
	legacyVCam := s.obs != nil && s.obs.VCamActive()
	vcamLive := s.vcam != nil && s.vcam.VCamActive()
	obsLive := pluginActive || legacyVCam
	live := uiLive || obsLive || vcamLive

	// Request words: the legacy OBS-section request is honoured while the
	// camera is the only OBS-section consumer; the dedicated section's request
	// is independent of the OBS plugin. Without a valid request (an older
	// filter, or the first frame before the camera stamped its words) the
	// legacy picture is CPU RGBA at the source size; the dedicated section's
	// fallback is chosen once the decoded size is known.
	var legacyReq obsfeed.VCamRequest
	legacyNV12 := false
	if legacyVCam && !pluginActive {
		if req, ok := s.obs.VCamRequest(); ok {
			legacyReq, legacyNV12 = req, true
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
	if legacyNV12 && (width%2 != 0 || height%2 != 0) {
		// The NV12 scaler works on even 4:2:0 dimensions. An odd decoded
		// picture falls back to the CPU RGBA picture, which the filter scales
		// itself as before.
		legacyNV12 = false
	}
	// Dedicated-section picture: the camera's requested output when it has a
	// valid request, otherwise the source-size NV12 picture when the even
	// decoded dimensions fit the slot (the filter scales a picture of another
	// size itself), and CPU RGBA at the source size otherwise. The dedicated
	// section is read only by filters that understand all three, so the NV12
	// fallbacks are safe there.
	var vcamReq obsfeed.VCamRequest
	vcamNV12 := false
	if vcamLive {
		req, ok := s.vcam.VCamRequest()
		vcamReq, vcamNV12 = vcamOutput(width, height, req, ok)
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
		if legacyNV12 {
			c, err = s.obs.AcquireNV12(legacyReq.Width, legacyReq.Height)
		} else {
			c, err = s.obs.Acquire(width, height)
		}
		if err == nil {
			obsClaim = c
		} else if !errors.Is(err, obsfeed.ErrNoSlot) {
			s.errRate.printf("video: obs publish: %v", err)
		}
	}
	var vcamClaim *obsfeed.Claim
	if vcamLive {
		var c *obsfeed.Claim
		var err error
		if vcamNV12 {
			c, err = s.vcam.AcquireNV12(vcamReq.Width, vcamReq.Height)
		} else {
			c, err = s.vcam.Acquire(width, height)
		}
		if err == nil {
			vcamClaim = c
		} else if !errors.Is(err, obsfeed.ErrNoSlot) {
			s.errRate.printf("video: virtual camera publish: %v", err)
		}
	}
	if uiClaim == nil && obsClaim == nil && vcamClaim == nil {
		if uiLive {
			s.gate.Published(false)
		}
		s.refreshMode(true)
		return false
	}
	// Prefer GPU-only NV12 -> shared BGRA8888 texture conversion when D3D11VA
	// is active and the UI consumer accepts DXGI shared handles. When another
	// section needs a CPU picture in the same frame the CPU readback path below
	// fills the UI slot too. If the GPU video processor fails or the UI reports
	// cross-adapter incompatibility, fall straight through to the CPU readback
	// on the same decoded frame.
	if uiClaim != nil && obsClaim == nil && vcamClaim == nil && s.pub.ConsumerAllowsGPUShare() && s.dec.CanRenderGPU() {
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
	// for the CPU outputs below (the UI slot and the dedicated virtual camera
	// section), so the plugin keeps the GPU path while either is live too.
	// The OBS ring uses its own pool range (GPURingSlots..2*GPURingSlots) so
	// the UI ring's CPU fallbacks never release a texture this ring still
	// advertises. Only a legacy camera reading the OBS section keeps the
	// section on CPU RGBA (the plugin falls back to the CPU path on its own
	// when it sees an RGBA slot).
	obsGPURendered := false
	if obsClaim != nil && !legacyVCam && s.obs.ConsumerStats().WantGPU && s.dec.CanRenderGPU() {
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
			if uiClaim == nil && vcamClaim == nil {
				s.countPicture(width, height)
				s.refreshMode(true)
				s.metrics.record(decodeTime, surf.Timings, s.obs.LastPublishNanos())
				return true
			}
		} else {
			s.errRate.printf("video: obs gpu zero-copy unavailable (%v); falling back to CPU readback", gpuErr)
		}
	}

	// CPU readback. All CPU outputs of this picture share one download:
	//   - the UI slot carries NV12 planes at the source size, which the UI's
	//     GPU renderer converts to RGB while sampling (a third less data than
	//     RGBA and no colour conversion);
	//   - the OBS section carries RGBA (converted from the same planes) for the
	//     plugin's CPU path, or the NV12 picture a legacy camera requested;
	//   - the dedicated virtual-camera section carries the scaled, letterboxed
	//     NV12 picture the camera requested (from the decoder's planes, or from
	//     the UI planes when the window is visible too), the source-size NV12
	//     picture when no valid request is stamped and the even decoded
	//     dimensions fit the slot, or CPU RGBA at the source size otherwise.
	var timings decode.DecodeTimings
	var color yuv.Color

	obsCPU := obsClaim != nil && !obsGPURendered
	vcamCPU := vcamClaim != nil

	// srcY/srcUV are the source-size NV12 planes every derived CPU output is
	// built from: the UI slot's planes when the window is live, otherwise the
	// sink's scratch buffer (only needed when two outputs both come from a CPU
	// picture, for example the OBS plugin's CPU path and the dedicated camera).
	var srcY, srcUV []byte
	srcStride, srcUVStride := width, (width+1)&^1
	uiComplete := false
	var srcErr error
	if uiClaim != nil {
		timings, color, srcErr = s.dec.CopyNV12To(uiClaim.Pixels(), uiClaim.UV(), uiClaim.Stride(), uiClaim.Stride())
		if srcErr == nil {
			uiComplete = true
			srcY, srcUV = uiClaim.Pixels(), uiClaim.UV()
			srcStride, srcUVStride = uiClaim.Stride(), uiClaim.Stride()
		}
	} else if obsCPU && vcamCPU {
		yLen := width * height
		uvLen := srcUVStride * ((height + 1) / 2)
		need := yLen + uvLen
		if cap(s.nv12Scratch) < need {
			s.nv12Scratch = make([]byte, need)
		}
		buf := s.nv12Scratch[:need]
		srcY, srcUV = buf[:yLen:yLen], buf[yLen:need]
		var t decode.DecodeTimings
		t, color, srcErr = s.dec.CopyNV12To(srcY, srcUV, width, srcUVStride)
		timings.TransferNanos += t.TransferNanos
		timings.ConvertNanos += t.ConvertNanos
	}

	var obsDone, vcamDone bool
	var convErr error
	if srcErr == nil {
		switch {
		case srcY != nil:
			// Derived from source-size NV12 planes (UI slot or scratch).
			if obsCPU {
				if err := s.fillClaimFromPlanes(obsClaim, legacyNV12, legacyReq, &timings,
					srcY, srcUV, width, height, srcStride, srcUVStride, color); err != nil {
					convErr = errors.Join(convErr, fmt.Errorf("video: convert for OBS: %w", err))
				} else {
					obsDone = true
				}
			}
			if vcamCPU {
				if err := s.fillClaimFromPlanes(vcamClaim, vcamNV12, vcamReq, &timings,
					srcY, srcUV, width, height, srcStride, srcUVStride, color); err != nil {
					convErr = errors.Join(convErr, fmt.Errorf("video: convert for virtual camera: %w", err))
				} else {
					vcamDone = true
				}
			}
		case obsCPU:
			// A single CPU output: convert straight from the decoder.
			if legacyNV12 {
				fit := obsfeed.FitRect(width, height, legacyReq.Width, legacyReq.Height)
				timings, convErr = s.dec.ScaleNV12To(obsClaim.Pixels(), legacyReq.Width, legacyReq.Height, fit.X, fit.Y, fit.W, fit.H)
			} else {
				timings, convErr = s.dec.CopyImageTo(obsClaim.Pixels(), obsClaim.Stride())
			}
			obsDone = convErr == nil
		case vcamCPU:
			if vcamNV12 {
				fit := obsfeed.FitRect(width, height, vcamReq.Width, vcamReq.Height)
				timings, convErr = s.dec.ScaleNV12To(vcamClaim.Pixels(), vcamReq.Width, vcamReq.Height, fit.X, fit.Y, fit.W, fit.H)
			} else {
				timings, convErr = s.dec.CopyImageTo(vcamClaim.Pixels(), vcamClaim.Stride())
			}
			vcamDone = convErr == nil
		}
	}

	published := uiComplete || obsGPURendered || obsDone || vcamDone
	if !published {
		uiClaim.Cancel()
		obsClaim.Cancel() // no-op when the OBS slot was already committed as GPU
		vcamClaim.Cancel()
		if uiLive {
			s.gate.Published(false)
		}
		if convErr == nil {
			convErr = srcErr
		}
		s.errRate.printf("video: convert: %v", convErr)
		s.refreshMode(true)
		return false
	}
	if srcErr != nil {
		s.errRate.printf("video: convert: %v", srcErr)
	}
	if convErr != nil {
		s.errRate.printf("video: convert: %v", convErr)
	}

	if uiComplete {
		s.dec.ReleaseGPUSlot(uiClaim.Index())
		uiClaim.CommitNV12(color)
	} else {
		uiClaim.Cancel()
	}
	if obsCPU {
		if obsDone {
			// The CPU picture replaces whatever GPU pool texture this ring's
			// slot index held (an OBS plugin holding the shared texture keeps
			// its own reference). The plugin caches opened shared textures by
			// handle, so tell it the released handles are gone once the CPU
			// picture is out.
			releasedGPU := s.dec.HasGPUPool()
			if releasedGPU {
				s.dec.ReleaseGPUSlot(obsGPUSlot(obsClaim.Index()))
			}
			if legacyNV12 {
				obsClaim.CommitNV12(obsfeed.NV12ColorBT709Studio)
			} else {
				obsClaim.Commit()
			}
			if releasedGPU {
				s.obs.BumpTextureEpoch()
			}
		} else {
			obsClaim.Cancel()
		}
	}
	if vcamClaim != nil {
		if vcamDone {
			if vcamNV12 {
				vcamClaim.CommitNV12(obsfeed.NV12ColorBT709Studio)
			} else {
				vcamClaim.Commit()
			}
		} else {
			vcamClaim.Cancel()
		}
	}
	if uiComplete || obsDone || vcamDone {
		// A CPU picture was published in this frame.
		s.zeroCopy = false
	}
	if uiLive {
		// The probe schedule counts a produced picture; a UI slot whose copy
		// failed (with only an OBS GPU picture published) reports none.
		s.gate.Published(uiComplete || uiClaim == nil)
	}
	s.countPicture(width, height)
	// Conversion may have triggered a hardware fallback, so report the mode
	// only after the picture was produced.
	s.refreshMode(true)
	// The publish timing comes from the section whose picture was committed.
	var publishNanos int64
	switch {
	case uiComplete:
		publishNanos = s.pub.LastPublishNanos()
	case obsGPURendered || obsDone:
		publishNanos = s.obs.LastPublishNanos()
	case vcamDone:
		publishNanos = s.vcam.LastPublishNanos()
	}
	s.metrics.record(decodeTime, timings, publishNanos)
	return true
}

// vcamOutput picks the dedicated-section picture for a decoded width x height
// picture: the camera's valid request when the decoded dimensions are even
// (the NV12 full-rect copy needs even 4:2:0 dimensions), otherwise the
// source-size NV12 picture when the even decoded dimensions fit the NV12 slot,
// otherwise ok=false, meaning the CPU RGBA fallback at the source size.
func vcamOutput(width, height int, req obsfeed.VCamRequest, requested bool) (obsfeed.VCamRequest, bool) {
	if width%2 != 0 || height%2 != 0 {
		return obsfeed.VCamRequest{}, false
	}
	if requested {
		return req, true
	}
	if width <= obsfeed.SlotCapacityWidth && height <= obsfeed.SlotCapacityHeight {
		return obsfeed.VCamRequest{Width: width, Height: height, Format: obsfeed.VCamFormatNV12}, true
	}
	return obsfeed.VCamRequest{}, false
}

// fillClaimFromPlanes fills one OBS or virtual-camera section slot from
// source-size NV12 planes: either the scaled, letterboxed NV12 picture the
// camera requested (nv12, req) or CPU RGBA at the source size. timings
// accumulates the conversion time.
func (s *frameSink) fillClaimFromPlanes(claim *obsfeed.Claim, nv12 bool, req obsfeed.VCamRequest, timings *decode.DecodeTimings,
	srcY, srcUV []byte, width, height, srcStride, srcUVStride int, color yuv.Color) error {
	if nv12 {
		fit := obsfeed.FitRect(width, height, req.Width, req.Height)
		st, err := s.dec.ScaleNV12Planes(claim.Pixels(), req.Width, req.Height, fit.X, fit.Y, fit.W, fit.H,
			srcY, srcUV, width, height, srcStride, srcUVStride, color)
		timings.ConvertNanos += st.ConvertNanos
		return err
	}
	st, err := s.dec.NV12ToRGBA(srcY, srcUV, width, height, srcStride, srcUVStride, color, claim.Pixels(), claim.Stride())
	timings.ConvertNanos += st.ConvertNanos
	return err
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

// refreshMode publishes the decoder mode for state. Before the first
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

// snapshotPicture captures the most recent picture as RGBA. Under s.mu it only
// detaches the pixels (a GPU readback or the detached copy Publisher.Latest
// makes); the NV12 to RGBA colour conversion runs after the lock is released,
// so a 4K screenshot does not stall the frame pipeline for the conversion.
func (s *frameSink) snapshotPicture() (*image.RGBA, error) {
	s.mu.Lock()
	if s.closed || s.pub == nil {
		s.mu.Unlock()
		return nil, errors.New("no active decoder")
	}
	slot, format, ok := s.pub.LatestSlot()
	if !ok {
		s.mu.Unlock()
		return nil, errors.New("no picture available yet")
	}
	if format == frames.FormatDXGIBGRA {
		if s.dec == nil {
			s.mu.Unlock()
			return nil, errors.New("no active decoder")
		}
		pic, err := s.dec.ReadbackSlotGPU(slot)
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return &image.RGBA{Pix: pic.Pixels, Stride: pic.Stride, Rect: image.Rect(0, 0, pic.Width, pic.Height)}, nil
	}
	pic, ok := s.pub.Latest()
	s.mu.Unlock()
	if !ok {
		return nil, errors.New("no picture available yet")
	}
	if pic.Format == frames.FormatNV12 {
		// Convert the planes the way the UI's GPU renderer does, so the
		// screenshot shows what is on screen. The planes are already a detached
		// copy, so the conversion needs no lock.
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
	s.nv12Scratch = nil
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
	if s.vcam != nil {
		s.vcam.ClearPicture()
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
