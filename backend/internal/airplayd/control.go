package airplayd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/mdns"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
	"github.com/Miku0139oao/MirrPane/backend/internal/trust"
)

// apiPendingLabelRunes caps remote-supplied sender labels and models in the
// control payload (defence in depth on top of the receiver's own cleanup).
const apiPendingLabelRunes = 64

// sanitizePendingSender bounds and cleans one receiver snapshot before it is
// written to the control response. Entries with an invalid fingerprint are
// dropped.
func sanitizePendingSender(p receiver.PendingSender) (receiver.PendingSender, bool) {
	if !trust.ValidFingerprint(p.Fingerprint) {
		return receiver.PendingSender{}, false
	}
	p.Remote = cleanAPIText(p.Remote, 64)
	p.Label = cleanAPIText(p.Label, apiPendingLabelRunes)
	p.Model = cleanAPIText(p.Model, apiPendingLabelRunes)
	if p.AgeSeconds < 0 {
		p.AgeSeconds = 0
	}
	return p, true
}

func sanitizePendingSenders(in []receiver.PendingSender) []receiver.PendingSender {
	if len(in) == 0 {
		return nil
	}
	out := make([]receiver.PendingSender, 0, len(in))
	for _, p := range in {
		if clean, ok := sanitizePendingSender(p); ok {
			out = append(out, clean)
		}
	}
	return out
}

// cleanAPIText keeps one remote-supplied display string to a single bounded
// line without control or format characters.
func cleanAPIText(value string, limit int) string {
	var b strings.Builder
	runes := 0
	for _, r := range strings.TrimSpace(value) {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if runes >= limit {
			break
		}
		b.WriteRune(r)
		runes++
	}
	return strings.TrimSpace(b.String())
}

func formatAPITime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// okResponse is the {"ok":true} answer shared by the control methods that
// change state without returning a payload.
type okResponse struct {
	OK bool `json:"ok"`
}

var apiOK = okResponse{OK: true}

// Parameter size limits, carried over from the HTTP bodies they replace.
const (
	maxSmallParams = 4096
	maxTrustParams = 1024
)

// decodeParams strictly decodes a method's params object: unknown fields,
// trailing data and payloads larger than limit are rejected. An omitted or
// null params field is treated as an empty JSON object so methods whose body
// is optional keep working with no params at all.
func decodeParams(params json.RawMessage, dst any, limit int) error {
	if len(params) > limit {
		return airplayrpc.BadRequest("invalid request: params too large")
	}
	raw := bytes.TrimSpace(params)
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return airplayrpc.BadRequest("invalid request: %s", err.Error())
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return airplayrpc.BadRequest("invalid request")
	}
	return nil
}

// quitFlushDelay is how long the quit method waits after returning its result
// before signaling shutdown, so the response has left the stdout pipe before
// Main's shutdown path runs.
const quitFlushDelay = 50 * time.Millisecond

// localIPCache caches the primary LAN IPv4 address so 350ms state polling
// does not enumerate OS adapters on every request.
type localIPCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	emptyTTL time.Duration
	now      func() time.Time
	lookup   func() string
	ip       string
	expires  time.Time
}

// lanIPLookup returns the address the UI and the SRT URL show: the one on the
// pinned broadcast interface when it has one (the address senders are told),
// otherwise the automatically selected LAN address.
func lanIPLookup(cfg *config.Config) func() string {
	if cfg == nil || cfg.BroadcastInterface == "" {
		return protocol.LocalIPv4
	}
	pinned := cfg.BroadcastInterface // changing it restarts the receiver
	return func() string {
		if ip, err := protocol.LocalIPv4For(pinned); err == nil {
			return ip
		}
		return protocol.LocalIPv4()
	}
}

func newLocalIPCache(ttl time.Duration, lookup func() string) *localIPCache {
	emptyTTL := ttl
	if emptyTTL > 5*time.Second {
		emptyTTL = 5 * time.Second
	}
	c := &localIPCache{
		ttl:      ttl,
		emptyTTL: emptyTTL,
		now:      time.Now,
		lookup:   lookup,
	}
	c.refreshLocked(c.now())
	return c
}

func (c *localIPCache) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if !c.expires.IsZero() && now.Before(c.expires) {
		return c.ip
	}
	c.refreshLocked(now)
	return c.ip
}

func (c *localIPCache) refreshLocked(now time.Time) {
	c.ip = c.lookup()
	ttl := c.ttl
	if c.ip == "" {
		ttl = c.emptyTTL
	}
	c.expires = now.Add(ttl)
}

// audioDeviceList is the JSON contract of the audio.devices and audio.device
// methods.
type audioDeviceList struct {
	Selected string   `json:"selected"`
	Devices  []string `json:"devices"`
	Default  string   `json:"default"`
}

// audioDeviceAPI serves the audio output device methods and owns the selected
// device name, so state and the device methods never race on cfg.AudioDevice.
type audioDeviceAPI struct {
	mu      *sync.Mutex
	cfg     *config.Config
	dir     string
	speaker *audioout.Player

	// Test seams; nil uses the real winmm enumeration.
	devicesFn func() ([]audioout.OutputDevice, error)
	defaultFn func() (audioout.OutputDevice, error)
}

func newAudioDeviceAPI(cfg *config.Config, dir string, speaker *audioout.Player, mu ...*sync.Mutex) *audioDeviceAPI {
	lock := &sync.Mutex{}
	if len(mu) > 0 && mu[0] != nil {
		lock = mu[0]
	}
	return &audioDeviceAPI{mu: lock, cfg: cfg, dir: dir, speaker: speaker}
}

// selected returns the configured output device name; empty means the system
// default.
func (a *audioDeviceAPI) selected() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg == nil {
		return ""
	}
	return a.cfg.AudioDevice
}

func (a *audioDeviceAPI) devices() ([]audioout.OutputDevice, error) {
	fn := a.devicesFn
	if fn == nil {
		fn = audioout.OutputDevices
	}
	return fn()
}

func (a *audioDeviceAPI) defaultName() string {
	fn := a.defaultFn
	if fn == nil {
		fn = audioout.DefaultOutputDevice
	}
	d, err := fn()
	if err != nil {
		return ""
	}
	return d.Name
}

func (a *audioDeviceAPI) snapshot(devices []audioout.OutputDevice) audioDeviceList {
	names := make([]string, 0, len(devices))
	for _, d := range devices {
		names = append(names, d.Name)
	}
	return audioDeviceList{
		Selected: a.selected(),
		Devices:  names,
		Default:  a.defaultName(),
	}
}

// list serves the audio.devices method.
func (a *audioDeviceAPI) list() (audioDeviceList, error) {
	devices, err := a.devices()
	if err != nil {
		return audioDeviceList{}, airplayrpc.Internal("%s", err.Error())
	}
	return a.snapshot(devices), nil
}

// set serves the audio.device method. name is the selected output device; an
// empty name selects the system default. The switch is applied first and then
// persisted to config.json; a save failure is reported after the switch.
func (a *audioDeviceAPI) set(name string) (audioDeviceList, error) {
	devices, err := a.devices()
	if err != nil {
		return audioDeviceList{}, airplayrpc.Internal("%s", err.Error())
	}
	if name != "" && !hasOutputDevice(devices, name) {
		return audioDeviceList{}, airplayrpc.BadRequest("unknown audio device: %s", name)
	}

	a.mu.Lock()
	if a.cfg != nil {
		a.cfg.AudioDevice = name
	}
	if a.speaker != nil {
		a.speaker.SetDevice(name)
	}
	var saveErr error
	switch {
	case a.cfg == nil:
		saveErr = errors.New("config unavailable")
	case a.dir == "":
		saveErr = errors.New("config directory unavailable")
	default:
		saveErr = a.cfg.Save(a.dir)
	}
	a.mu.Unlock()
	if saveErr != nil {
		return audioDeviceList{}, airplayrpc.Internal("save config: %s", saveErr.Error())
	}
	return a.snapshot(devices), nil
}

func hasOutputDevice(devices []audioout.OutputDevice, name string) bool {
	for _, d := range devices {
		if d.Name == name {
			return true
		}
	}
	return false
}

// controlOptions carries the optional wiring of newControlAPI.
type controlOptions struct {
	dir        string
	mdnsStatus func() mdns.Status
}

// controlOption configures one newControlAPI instance.
type controlOption func(*controlOptions)

// withConfigDir names the folder config.json lives in; audio.device and
// srt.set persist their choices there.
func withConfigDir(dir string) controlOption {
	return func(o *controlOptions) { o.dir = dir }
}

// withMDNSStatus exposes the advertiser's live state in the state method.
func withMDNSStatus(fn func() mdns.Status) controlOption {
	return func(o *controlOptions) { o.mdnsStatus = fn }
}

// methodFunc implements one control method. params is the raw JSON params
// field of the request (nil when omitted).
type methodFunc func(ctx context.Context, params json.RawMessage) (any, error)

// controlAPI is the receiver's control surface: every operation the UI can
// perform is a named method dispatched through Handle. The UI reaches it over
// the child process's stdin/stdout pipes via internal/airplayrpc; nothing is
// exposed on the network. The live FLV output (liveout.go) is a separate
// loopback HTTP listener for OBS and is unaffected.
type controlAPI struct {
	info       protocol.DeviceInfo
	port       int
	cfg        *config.Config
	state      *runtimeState
	sink       *frameSink
	recv       receiverControl
	speaker    *audioout.Player
	shotsDir   string
	am         *androidManager
	rec        *screenRecorder
	live       *liveOutput
	srtOut     *srtOutput
	quit       chan<- struct{}
	mdnsStatus func() mdns.Status
	ipCache    *localIPCache
	cfgMu      sync.Mutex
	audio      *audioDeviceAPI
	srt        *srtAPI

	methods map[string]methodFunc
}

// newControlAPI builds the control surface over the receiver components. quit
// receives the shutdown request from the quit method; nil disables it (tests
// that never quit).
func newControlAPI(
	info protocol.DeviceInfo,
	port int,
	cfg *config.Config,
	state *runtimeState,
	sink *frameSink,
	recv receiverControl,
	speaker *audioout.Player,
	shotsDir string,
	am *androidManager,
	rec *screenRecorder,
	live *liveOutput,
	srtOut *srtOutput,
	quit chan<- struct{},
	opts ...controlOption,
) *controlAPI {
	var options controlOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	ipCache := newLocalIPCache(30*time.Second, lanIPLookup(cfg))
	a := &controlAPI{
		info:       info,
		port:       port,
		cfg:        cfg,
		state:      state,
		sink:       sink,
		recv:       recv,
		speaker:    speaker,
		shotsDir:   shotsDir,
		am:         am,
		rec:        rec,
		live:       live,
		srtOut:     srtOut,
		quit:       quit,
		mdnsStatus: options.mdnsStatus,
		ipCache:    ipCache,
	}
	a.audio = newAudioDeviceAPI(cfg, options.dir, speaker, &a.cfgMu)
	a.srt = newSRTAPI(cfg, options.dir, srtOut, ipCache.get)
	a.srt.mu = &a.cfgMu
	a.methods = map[string]methodFunc{
		"state":      a.handleState,
		"quit":       a.handleQuit,
		"artwork":    a.handleArtwork,
		"disconnect": a.handleDisconnect,

		"android.devices":    a.handleAndroidDevices,
		"android.wireless":   a.handleAndroidWireless,
		"android.mdns":       a.handleAndroidMdns,
		"android.pair":       a.handleAndroidPair,
		"android.connect":    a.handleAndroidConnect,
		"android.disconnect": a.handleAndroidDisconnect,
		"android.input":      a.handleAndroidInput,
		"android.display":    a.handleAndroidDisplay,
		"android.push":       a.handleAndroidPush,

		"trust.list":    a.handleTrustList,
		"trust.approve": a.trustDecision(true),
		"trust.reject":  a.trustDecision(false),
		"trust.reset":   a.handleTrustReset,
		"trust.revoke":  a.handleTrustRevoke,

		"audio.set":     a.handleAudioSet,
		"audio.devices": a.handleAudioDevices,
		"audio.device":  a.handleAudioDevice,

		"srt.set": a.handleSRTSet,

		"snapshot": a.handleSnapshot,

		"record.quality": a.handleRecordQuality,
		"record.start":   a.handleRecordStart,
		"record.stop":    a.handleRecordStop,

		"replay.save":   a.handleReplaySave,
		"replay.enable": a.handleReplayEnable,
	}
	return a
}

// Handle dispatches one control method.
func (a *controlAPI) Handle(ctx context.Context, method string, params json.RawMessage) (any, error) {
	fn, ok := a.methods[method]
	if !ok {
		return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
	}
	if fn == nil {
		return nil, airplayrpc.Unavailable("%s is unavailable", method)
	}
	return fn(ctx, params)
}

// handleState reports the receiver's full runtime state: the receiver core,
// frame sink metrics, audio device metrics, pending senders, now playing,
// recording and replay state, live output, SRT output, mDNS status and the
// Android session.
func (a *controlAPI) handleState(_ context.Context, _ json.RawMessage) (any, error) {
	status, reason, sender, uptime := a.state.snapshot()
	width, height := 0, 0
	var pictures uint64
	var stats SinkStats
	decoderMode := ""
	obsPlugin := false
	virtualCamera := false
	if a.sink != nil {
		width, height = a.sink.Size()
		pictures = a.sink.Frames()
		stats = a.sink.Stats()
		decoderMode = a.sink.Mode()
		obsPlugin = a.sink.ObsPluginActive()
		virtualCamera = a.sink.VirtualCameraActive()
	}
	muted := false
	volume := 1.0
	var audioStats audioout.Stats
	if a.speaker != nil {
		muted = a.speaker.Muted()
		volume = a.speaker.Volume()
		audioStats = a.speaker.Stats()
	}
	source := ""
	var androidState *apiAndroid
	if a.am != nil {
		s := a.am.Status()
		androidState = &s
		// An Android session owns the display while AirPlay is not live; the
		// UI switches on status exactly as it does for a phone. An AirPlay
		// probe (StatusConnecting) does not take the display from Android:
		// only a live AirPlay session preempts it.
		if s.Phase == androidLive && status != receiver.StatusLive {
			source = "android"
			status = receiver.StatusLive
			reason = ""
			sender = firstNonEmpty(s.Device, s.Model, s.Serial)
			width, height = s.Width, s.Height
		} else if s.Phase == androidConnecting && status == receiver.StatusIdle {
			source = "android"
			status = receiver.StatusConnecting
			reason = s.Reason
			sender = firstNonEmpty(s.Device, s.Serial)
		} else if s.Phase == androidError && status == receiver.StatusIdle {
			source = "android"
			status = receiver.StatusIdle
			reason = s.Error
		}
	}
	body := apiState{
		Status:      statusName(status),
		Reason:      reason,
		Source:      source,
		Name:        a.info.Name,
		IP:          a.ipCache.get(),
		Port:        a.port,
		Sender:      sender,
		Width:       width,
		Height:      height,
		VideoFrames: frameCount.Load(),
		AudioFrames: audioFrames.Load(),
		Pictures:    pictures,
		// "dropped" stays the honest slot-contention counter; producer→
		// consumer lag is reported separately so a hidden window does not
		// look like dropped frames forever.
		Dropped:         stats.RawDropped,
		Decoder:         decoderMode,
		Muted:           muted,
		Volume:          volume,
		UptimeSecs:      uptime.Seconds(),
		Version:         protocol.SourceVersion,
		TargetWidth:     a.cfg.Width,
		TargetHeight:    a.cfg.Height,
		MaxFPS:          a.cfg.MaxFPS,
		DecoderMode:     a.cfg.DecoderMode,
		ColorRange:      a.cfg.ColorRange,
		ScaleFilter:     a.cfg.ScaleFilter,
		AudioBuffer:     a.cfg.AudioBuffer,
		AudioDevice:     a.audio.selected(),
		RequireApproval: a.cfg.RequireApproval,
		Android:         androidState,
		ObsPlugin:       obsPlugin,
		VirtualCamera:   virtualCamera,

		FPS:                stats.FPS,
		DecodeAvgMs:        stats.DecodeAvgMs,
		DecodeP95Ms:        stats.DecodeP95Ms,
		DownloadAvgMs:      stats.DownloadAvgMs,
		DownloadP95Ms:      stats.DownloadP95Ms,
		ConvertAvgMs:       stats.ConvertAvgMs,
		ConvertP95Ms:       stats.ConvertP95Ms,
		PublishAvgMs:       stats.PublishAvgMs,
		PublishP95Ms:       stats.PublishP95Ms,
		LagFrames:          stats.LagFrames,
		ConsumerAgeMs:      stats.ConsumerAgeMs,
		ConsumerAdopted:    stats.ConsumerAdopted,
		HWMode:             decoderMode,
		GPUZeroCopy:        stats.GPUZeroCopy,
		AudioOccupancy:     audioStats.OccupancyMs,
		AudioUnderruns:     audioStats.UnderrunCount,
		AudioHighWater:     audioStats.HighWaterMs,
		AudioTrims:         audioStats.TrimCount,
		AudioMaxInFlight:   audioStats.MaxInFlight,
		AudioDeviceErrors:  audioStats.DeviceErrors,
		AudioDeviceReopens: audioStats.DeviceReopens,
	}
	if a.recv != nil {
		body.AudioLateDrop = a.recv.AudioLateDropped()
		diag := a.recv.AudioDiagnostics()
		body.AudioDataRx = diag.DataRx
		body.AudioControlRx = diag.ControlRx
		body.AudioPeerDrops = diag.PeerDrops
		body.AudioShortDrops = diag.ShortDrops
		body.AudioSourceDrops = diag.SourceDrops
		body.AudioControlRTPDrops = diag.ControlRTPDrops
		if pending := sanitizePendingSenders(a.recv.PendingSenders()); len(pending) > 0 {
			first := pending[0]
			body.PendingSender = &first
			body.PendingSenders = pending
		}
		if np := a.recv.NowPlaying(); !np.Empty() {
			body.NowPlaying = &apiNowPlaying{
				Title:       np.Title,
				Artist:      np.Artist,
				Album:       np.Album,
				AlbumArtist: np.AlbumArtist,
				Genre:       np.Genre,
				ArtworkID:   np.ArtworkID,
				ArtworkType: np.ArtworkType,
			}
		}
	}
	if a.rec != nil {
		recording := a.rec.Status()
		body.Recording = &recording
		replay := a.rec.ReplayStatus()
		body.ReplayEnabled = replay.Enabled
		body.ReplayAvailable = replay.Available
		body.ReplayBufferedSeconds = replay.BufferedSeconds
		body.ReplaySaving = replay.Saving
	}
	if a.live != nil {
		body.ObsURL = a.live.URL()
		body.ObsClients = a.live.Clients()
	}
	if a.srtOut != nil {
		s := a.srt.snapshot()
		body.SRTURL = s.URL
		body.SRTPort = s.Port
		body.SRTClients = s.Clients
		body.SRTError = s.Error
		body.SRTEncrypted = s.Encrypted
		body.SRTMaxClients = s.MaxClients
		body.SRTBindAddress = s.BindAddress
	}
	if a.mdnsStatus != nil {
		ms := a.mdnsStatus()
		body.MDNSAdvertising = ms.Advertising
		body.MDNSWatching = ms.Watching
		body.MDNSInterface = ms.Interface
		body.MDNSIPv4 = append([]string(nil), ms.IPv4...)
		body.MDNSIPv6 = append([]string(nil), ms.IPv6...)
		body.MDNSLastError = ms.LastError
		body.MDNSRetrying = ms.Retrying
	}
	if a.cfg != nil {
		body.BroadcastInterface = a.cfg.BroadcastInterface
	}
	return body, nil
}

// handleQuit asks the receiver to shut down gracefully: the UI uses it
// instead of killing the child so the mDNS goodbye goes out and any recording
// is finalized. It answers first, then signals Main's shutdown path (the same
// one a stop signal takes) once the result has left.
func (a *controlAPI) handleQuit(_ context.Context, _ json.RawMessage) (any, error) {
	if a.quit != nil {
		go func() {
			// Give the response a moment to leave the stdout pipe before
			// Main's deferred shutdown runs.
			time.Sleep(quitFlushDelay)
			select {
			case a.quit <- struct{}{}:
			default:
			}
		}()
	}
	return apiOK, nil
}

// artworkResult carries the current track's cover picture. Mime is set when
// Data is present; an empty Data means the receiver holds no artwork.
type artworkResult struct {
	Data string `json:"data,omitempty"` // standard base64
	Mime string `json:"mime,omitempty"`
}

// handleArtwork returns the current track's cover picture, base64-encoded.
func (a *controlAPI) handleArtwork(_ context.Context, _ json.RawMessage) (any, error) {
	if a.recv == nil {
		return artworkResult{}, nil
	}
	data, mime := a.recv.Artwork()
	if len(data) == 0 {
		return artworkResult{}, nil
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	return artworkResult{Data: base64.StdEncoding.EncodeToString(data), Mime: mime}, nil
}

// handleDisconnect drops the active mirroring session. One disconnect serves
// both sources: an Android session ends without touching the AirPlay pairing,
// and vice versa.
func (a *controlAPI) handleDisconnect(_ context.Context, _ json.RawMessage) (any, error) {
	if a.am != nil && a.am.Active() {
		a.am.Stop()
	} else if a.recv != nil {
		a.recv.Disconnect()
	}
	return apiOK, nil
}

// trustedSenderJSON is one enrolled sender in the trust.list answer.
// Fingerprints are the only identifying trust material; labels and models
// come from the remote device.
type trustedSenderJSON struct {
	Fingerprint string `json:"fingerprint"`
	Label       string `json:"label,omitempty"`
	Model       string `json:"model,omitempty"`
	LastRemote  string `json:"lastRemote,omitempty"`
	FirstSeen   string `json:"firstSeen,omitempty"`
	LastSeen    string `json:"lastSeen,omitempty"`
}

// handleTrustList lists the enrolled senders with the display metadata
// recorded when each was approved or last seen.
func (a *controlAPI) handleTrustList(_ context.Context, _ json.RawMessage) (any, error) {
	if a.recv == nil {
		return nil, airplayrpc.Unavailable("receiver unavailable")
	}
	senders := make([]trustedSenderJSON, 0, 8)
	for _, sender := range a.recv.TrustedSenders() {
		if !trust.ValidFingerprint(sender.Fingerprint) {
			continue
		}
		senders = append(senders, trustedSenderJSON{
			Fingerprint: sender.Fingerprint,
			Label:       cleanAPIText(sender.Label, apiPendingLabelRunes),
			Model:       cleanAPIText(sender.Model, apiPendingLabelRunes),
			LastRemote:  cleanAPIText(sender.LastRemote, 64),
			FirstSeen:   formatAPITime(sender.FirstSeen),
			LastSeen:    formatAPITime(sender.LastSeen),
		})
	}
	return struct {
		Senders []trustedSenderJSON `json:"senders"`
	}{Senders: senders}, nil
}

// trustDecision builds the trust.approve / trust.reject method.
func (a *controlAPI) trustDecision(approve bool) methodFunc {
	return func(_ context.Context, params json.RawMessage) (any, error) {
		var req struct {
			Fingerprint string `json:"fingerprint"`
		}
		if err := decodeParams(params, &req, maxTrustParams); err != nil || !trust.ValidFingerprint(req.Fingerprint) {
			return nil, airplayrpc.BadRequest("invalid sender fingerprint")
		}
		if a.recv == nil {
			return nil, airplayrpc.Unavailable("receiver unavailable")
		}
		var err error
		if approve {
			err = a.recv.ApproveSender(req.Fingerprint)
		} else {
			err = a.recv.RejectSender(req.Fingerprint)
		}
		if err != nil {
			switch {
			case errors.Is(err, receiver.ErrInvalidFingerprint):
				return nil, airplayrpc.BadRequest("%s", err.Error())
			case errors.Is(err, receiver.ErrNotPending):
				return nil, airplayrpc.NotFound("%s", err.Error())
			default:
				return nil, airplayrpc.Internal("%s", err.Error())
			}
		}
		return apiOK, nil
	}
}

// handleTrustReset clears all remembered trusted senders.
func (a *controlAPI) handleTrustReset(_ context.Context, _ json.RawMessage) (any, error) {
	if a.recv == nil {
		return nil, airplayrpc.Unavailable("receiver unavailable")
	}
	if err := a.recv.ClearTrustedSenders(); err != nil {
		return nil, airplayrpc.Internal("%s", err.Error())
	}
	return apiOK, nil
}

// handleTrustRevoke removes one trusted sender. Revoking the sender that owns
// the active stream drops that stream immediately.
func (a *controlAPI) handleTrustRevoke(_ context.Context, params json.RawMessage) (any, error) {
	var req struct {
		Fingerprint string `json:"fingerprint"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
	}
	if !trust.ValidFingerprint(req.Fingerprint) {
		return nil, airplayrpc.BadRequest("invalid sender fingerprint")
	}
	if a.recv == nil {
		return nil, airplayrpc.Unavailable("receiver unavailable")
	}
	if err := a.recv.RevokeTrustedSender(req.Fingerprint); err != nil {
		switch {
		case errors.Is(err, receiver.ErrInvalidFingerprint):
			return nil, airplayrpc.BadRequest("%s", err.Error())
		case errors.Is(err, receiver.ErrUnknownTrustedSender):
			return nil, airplayrpc.NotFound("%s", err.Error())
		default:
			return nil, airplayrpc.Internal("%s", err.Error())
		}
	}
	return apiOK, nil
}

// handleAudioSet updates mute state and/or linear volume [0.0, 1.0].
func (a *controlAPI) handleAudioSet(_ context.Context, params json.RawMessage) (any, error) {
	var req struct {
		Muted  *bool    `json:"muted"`
		Volume *float64 `json:"volume"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
	}
	if a.speaker != nil {
		if req.Muted != nil {
			a.speaker.SetMuted(*req.Muted)
		}
		if req.Volume != nil {
			a.speaker.SetVolume(*req.Volume)
		}
	}
	return apiOK, nil
}

func (a *controlAPI) handleAudioDevices(_ context.Context, _ json.RawMessage) (any, error) {
	return a.audio.list()
}

func (a *controlAPI) handleAudioDevice(_ context.Context, params json.RawMessage) (any, error) {
	var req struct {
		Name *string `json:"name"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
	}
	if req.Name == nil {
		return nil, airplayrpc.BadRequest("missing 'name'")
	}
	return a.audio.set(*req.Name)
}

func (a *controlAPI) handleSRTSet(_ context.Context, params json.RawMessage) (any, error) {
	return a.srt.set(params)
}

// handleSnapshot captures the latest decoded frame to PNG and returns the
// file path.
func (a *controlAPI) handleSnapshot(_ context.Context, _ json.RawMessage) (any, error) {
	if a.sink == nil {
		return nil, airplayrpc.Unavailable("no active video sink")
	}
	outPath, err := a.sink.SnapshotPNG(a.shotsDir)
	if err != nil {
		return nil, airplayrpc.Conflict("%s", err.Error())
	}
	return map[string]string{"path": outPath}, nil
}

// handleRecordQuality tells the recorder which quality level the next
// recording will ask for, before any stream starts: the warm encoder of an
// AirPlay stream is pre-opened at that target, so a recording armed
// mid-stream adopts it instead of paying a fresh encoder open. An empty
// quality means high; an unknown level is refused and leaves the stored
// preference unchanged.
func (a *controlAPI) handleRecordQuality(_ context.Context, params json.RawMessage) (any, error) {
	var req struct {
		Quality string `json:"quality"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
	}
	if a.rec == nil {
		return nil, airplayrpc.Unavailable("錄影器不可用")
	}
	if err := a.rec.SetQuality(req.Quality); err != nil {
		return nil, airplayrpc.BadRequest("%s", err.Error())
	}
	return apiOK, nil
}

// handleRecordStart begins saving the live mirror stream. The params are
// optional: dir picks the folder chosen in the settings, format "mkv" keeps
// the lossless Matroska file instead of converting to MP4, quality picks the
// H.264 target for re-encoded recordings, name sets the file name template
// (see package recname), audioOnly records only the soundtrack of a video
// session and forceEncode re-encodes pictures at the selected quality even
// when they could be copied through unchanged. Omitted fields use the
// receiver's defaults: its recordings folder, MP4, high quality, passthrough
// where possible and the default file name.
func (a *controlAPI) handleRecordStart(_ context.Context, params json.RawMessage) (any, error) {
	var req struct {
		Dir         string `json:"dir"`
		Format      string `json:"format"`
		Quality     string `json:"quality"`
		Name        string `json:"name"`
		AudioOnly   bool   `json:"audioOnly"`
		ForceEncode bool   `json:"forceEncode"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
	}
	if a.rec == nil {
		return nil, airplayrpc.Unavailable("錄影器不可用")
	}
	status, reason, _, _ := a.state.snapshot()
	liveAirplay := status == receiver.StatusLive
	var androidState apiAndroid
	if a.am != nil {
		androidState = a.am.Status()
	}
	liveAndroid := androidState.Phase == androidLive
	if !liveAirplay && !liveAndroid {
		return nil, airplayrpc.Conflict("目前沒有進行中的鏡像，無法開始錄影")
	}
	opt := recordOptions{
		dir:          strings.TrimSpace(req.Dir),
		format:       strings.ToLower(strings.TrimSpace(req.Format)),
		quality:      strings.ToLower(strings.TrimSpace(req.Quality)),
		nameTemplate: recname.SanitizeTemplate(req.Name),
		forceEncode:  req.ForceEncode,
	}
	if liveAirplay {
		opt.source = recordSourceAirPlay
		opt.audioOnly = reason == "audio" || req.AudioOnly
		opt.withAudio = true
	} else {
		opt.source = recordSourceAndroid
		opt.audioOnly = req.AudioOnly
		opt.withAudio = androidState.Audio || req.AudioOnly
	}
	path, err := a.rec.Start(opt)
	if err != nil {
		return nil, airplayrpc.Conflict("%s", err.Error())
	}
	if liveAndroid {
		// scrcpy sends frames only when the screen changes; reset the encoder
		// so a recording on a resting phone gets its first IDR now.
		a.am.RequestKeyframe()
	}
	return map[string]string{"path": path}, nil
}

// handleRecordStop ends the active recording. The receiver finalizes the file
// and reports it through the polled state's Recording field.
func (a *controlAPI) handleRecordStop(_ context.Context, _ json.RawMessage) (any, error) {
	if a.rec == nil {
		return nil, airplayrpc.Unavailable("錄影器不可用")
	}
	if err := a.rec.Stop(); err != nil {
		return nil, airplayrpc.Conflict("%s", err.Error())
	}
	return apiOK, nil
}

// handleReplaySave clips the last seconds of the live mirror stream from the
// instant-replay ring buffer into a normal recording file. The params are
// optional: seconds picks the window (1..60 s, default 30), dir the
// destination folder (must be absolute; empty uses the receiver's recordings
// folder), format "mp4"|"mkv" the container (default mp4), quality the H.264
// target of re-encoded (AirPlay) replay streams (default high) and name the
// file name template. The save is serialized: a second request while one is
// writing or converting is refused as a conflict. The answer names the final
// playable file; when an MP4 conversion fails the complete Matroska file is
// returned instead with a "note".
func (a *controlAPI) handleReplaySave(_ context.Context, params json.RawMessage) (any, error) {
	var req struct {
		Seconds int    `json:"seconds"`
		Dir     string `json:"dir"`
		Format  string `json:"format"`
		Quality string `json:"quality"`
		Name    string `json:"name"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
	}
	if a.rec == nil {
		return nil, airplayrpc.Unavailable("%s", errReplayUnavailable.Error())
	}
	res, err := a.rec.SaveReplay(replaySaveOptions{
		Seconds: req.Seconds,
		Dir:     req.Dir,
		Format:  req.Format,
		Quality: req.Quality,
		Name:    req.Name,
	})
	if err != nil {
		switch {
		case errors.Is(err, errReplayInvalidInput):
			return nil, airplayrpc.BadRequest("%s", err.Error())
		case errors.Is(err, errReplayDisabled), errors.Is(err, errReplayNoLiveStream),
			errors.Is(err, errReplayNotEnough), errors.Is(err, errReplayBusy):
			return nil, airplayrpc.Conflict("%s", err.Error())
		default:
			return nil, airplayrpc.Internal("%s", err.Error())
		}
	}
	return res, nil
}

// handleReplayEnable turns instant-replay buffering on or off. Disabling
// drops the buffer and retires the AirPlay replay encoder, so no encoding
// cost is paid while it stays off. The receiver starts with replay enabled;
// this method exists so the settings UI can turn it off.
func (a *controlAPI) handleReplayEnable(_ context.Context, params json.RawMessage) (any, error) {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decodeParams(params, &req, maxTrustParams); err != nil {
		return nil, err
	}
	if req.Enabled == nil {
		return nil, airplayrpc.BadRequest("missing 'enabled'")
	}
	if a.rec == nil {
		return nil, airplayrpc.Unavailable("%s", errReplayUnavailable.Error())
	}
	a.rec.SetReplayEnabled(*req.Enabled)
	return struct {
		OK      bool `json:"ok"`
		Enabled bool `json:"enabled"`
	}{OK: true, Enabled: *req.Enabled}, nil
}

// silence unused-import guards when build tags trim optional pieces.
var _ = log.Printf
