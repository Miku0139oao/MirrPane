package airplayd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/mdns"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
	"github.com/Miku0139oao/MirrPane/backend/internal/scrcpy"
	"github.com/Miku0139oao/MirrPane/backend/internal/trust"
)

// apiPendingLabelRunes caps remote-supplied sender labels and models in the
// local API payload (defence in depth on top of the receiver's own cleanup).
const apiPendingLabelRunes = 64

// resolveAPIOptions splits the trailing variadic argument of apiHandler into
// the config folder and an optional explicit token.
type apiMDNSOption struct {
	status func() mdns.Status
}

// withMDNSStatus exposes the advertiser's live state in /api/state.
func withMDNSStatus(fn func() mdns.Status) apiMDNSOption {
	return apiMDNSOption{status: fn}
}

func resolveAPIOptions(extra []any) (dir, token string, mdnsStatus func() mdns.Status) {
	dirSet, tokenSet := false, false
	for _, value := range extra {
		switch v := value.(type) {
		case string:
			if !dirSet {
				dir, dirSet = v, true
			}
		case apiTokenOption:
			token, tokenSet = v.token, true
		case apiMDNSOption:
			mdnsStatus = v.status
		}
	}
	if !tokenSet {
		// Tests that construct apiHandler directly predate bearer tokens and
		// call the handler without headers. Every real receiver process (built
		// with go build, where testing.Testing() is false) enforces APIToken().
		// Security tests opt in explicitly with apiWithToken.
		if !testing.Testing() {
			token = APIToken()
		}
	}
	return dir, token, mdnsStatus
}

// sanitizePendingSender bounds and cleans one receiver snapshot before it is
// written to the local API. Entries with an invalid fingerprint are dropped.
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

// decodeAPIJSON decodes one small JSON body and rejects unknown fields and
// trailing data, as the trust endpoints do.
func decodeAPIJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

// maxAndroidInputBody bounds POST /api/android/input. A full batch of pointer
// or key events is only a few KiB; the headroom covers batches carrying text
// or a maximum-size clipboard payload (~256 KiB before JSON escaping).
const maxAndroidInputBody = 512 << 10

// decodeAndroidInputRequest parses POST /api/android/input. Two formats are
// accepted: the original single event (one androidInput object at the top
// level) and a batch {"events":[{...},...]} of at most maxAndroidInputBatch
// events. Unknown fields and trailing data are rejected in both forms, and a
// batch must not also carry top-level event fields. The batch flag tells the
// caller which format was used so a single event keeps its exact legacy
// response.
func decodeAndroidInputRequest(w http.ResponseWriter, r *http.Request) (events []androidInput, batch bool, ok bool) {
	var req struct {
		androidInput
		Events json.RawMessage `json:"events"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAndroidInputBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
		return nil, false, false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return nil, false, false
	}
	if len(req.Events) == 0 {
		return []androidInput{req.androidInput}, false, true
	}
	if req.androidInput != (androidInput{}) {
		http.Error(w, "invalid request: 'events' cannot be combined with a top-level event", http.StatusBadRequest)
		return nil, false, false
	}
	// Decode the event array through RawMessages so the batch size is checked
	// before allocating one androidInput per element, and so every element is
	// decoded with DisallowUnknownFields just like the single-event format.
	var raw []json.RawMessage
	eventsDecoder := json.NewDecoder(bytes.NewReader(req.Events))
	if err := eventsDecoder.Decode(&raw); err != nil {
		http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
		return nil, false, false
	}
	if len(raw) == 0 {
		http.Error(w, "invalid request: 'events' must not be empty", http.StatusBadRequest)
		return nil, false, false
	}
	if len(raw) > maxAndroidInputBatch {
		http.Error(w, fmt.Sprintf("一次最多送出 %d 個輸入事件", maxAndroidInputBatch), http.StatusBadRequest)
		return nil, false, false
	}
	events = make([]androidInput, len(raw))
	for i, item := range raw {
		eventDecoder := json.NewDecoder(bytes.NewReader(item))
		eventDecoder.DisallowUnknownFields()
		if err := eventDecoder.Decode(&events[i]); err != nil {
			http.Error(w, fmt.Sprintf("invalid request: event %d: %v", i+1, err), http.StatusBadRequest)
			return nil, false, false
		}
	}
	return events, true, true
}

// quitFlushDelay is how long POST /api/quit waits after flushing its response
// before signaling shutdown, so the UI reads the answer before the API
// listener closes.
const quitFlushDelay = 50 * time.Millisecond

// localIPCache caches the primary LAN IPv4 address so 350ms /api/state polling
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

// audioDeviceList is the JSON contract of GET /api/audio/devices and the
// response of POST /api/audio/device.
type audioDeviceList struct {
	Selected string   `json:"selected"`
	Devices  []string `json:"devices"`
	Default  string   `json:"default"`
}

// audioDeviceAPI serves the audio output device endpoints and owns the selected
// device name, so /api/state and the device endpoints never race on
// cfg.AudioDevice.
type audioDeviceAPI struct {
	mu      sync.Mutex
	cfg     *config.Config
	dir     string
	speaker *audioout.Player

	// Test seams; nil uses the real winmm enumeration.
	devicesFn func() ([]audioout.OutputDevice, error)
	defaultFn func() (audioout.OutputDevice, error)
}

func newAudioDeviceAPI(cfg *config.Config, dir string, speaker *audioout.Player) *audioDeviceAPI {
	return &audioDeviceAPI{cfg: cfg, dir: dir, speaker: speaker}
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

// handleList serves GET /api/audio/devices.
func (a *audioDeviceAPI) handleList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	devices, err := a.devices()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(a.snapshot(devices))
}

// handleSet serves POST /api/audio/device. The body is {"name": "..."}, with
// an empty name selecting the system default. The switch is applied first and
// then persisted to config.json; a save failure is reported after the switch.
func (a *audioDeviceAPI) handleSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Name *string `json:"name"`
	}
	if !decodeAPIJSON(w, r, &req) {
		return
	}
	if req.Name == nil {
		http.Error(w, "missing 'name'", http.StatusBadRequest)
		return
	}
	name := *req.Name
	devices, err := a.devices()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if name != "" && !hasOutputDevice(devices, name) {
		http.Error(w, "unknown audio device: "+name, http.StatusBadRequest)
		return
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
		http.Error(w, "save config: "+saveErr.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(a.snapshot(devices))
}

func hasOutputDevice(devices []audioout.OutputDevice, name string) bool {
	for _, d := range devices {
		if d.Name == name {
			return true
		}
	}
	return false
}

// apiHandler serves the localhost endpoints the app polls and calls. It is
// bound to 127.0.0.1 only and guarded by requireLocalHostAndOrigin. quit
// receives the shutdown request from POST /api/quit; nil disables the endpoint
// (tests that never quit). Trailing options are the folder config.json lives
// in (where POST /api/audio/device persists the selected output device) and,
// for tests, apiWithToken; strings are accepted so existing call sites that
// pass the folder directly keep compiling.
func apiHandler(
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
	extra ...any,
) http.Handler {
	ipCache := newLocalIPCache(30*time.Second, protocol.LocalIPv4)
	dir, token, mdnsStatus := resolveAPIOptions(extra)
	audioDevices := newAudioDeviceAPI(cfg, dir, speaker)
	srtAPI := newSRTAPI(cfg, dir, srtOut, ipCache.get)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		status, reason, sender, uptime := state.snapshot()
		width, height := 0, 0
		var pictures uint64
		var stats SinkStats
		decoderMode := ""
		obsPlugin := false
		virtualCamera := false
		if sink != nil {
			width, height = sink.Size()
			pictures = sink.Frames()
			stats = sink.Stats()
			decoderMode = sink.Mode()
			obsPlugin = sink.ObsPluginActive()
			virtualCamera = sink.VirtualCameraActive()
		}
		muted := false
		volume := 1.0
		var audioStats audioout.Stats
		if speaker != nil {
			muted = speaker.Muted()
			volume = speaker.Volume()
			audioStats = speaker.Stats()
		}
		source := ""
		var androidState *apiAndroid
		if am != nil {
			a := am.Status()
			androidState = &a
			// An Android session owns the display while AirPlay is not live; the
			// UI switches on status exactly as it does for a phone. An AirPlay
			// probe (StatusConnecting) does not take the display from Android:
			// only a live AirPlay session preempts it.
			if a.Phase == androidLive && status != receiver.StatusLive {
				source = "android"
				status = receiver.StatusLive
				reason = ""
				sender = firstNonEmpty(a.Device, a.Model, a.Serial)
				width, height = a.Width, a.Height
			} else if a.Phase == androidConnecting && status == receiver.StatusIdle {
				source = "android"
				status = receiver.StatusConnecting
				reason = a.Reason
				sender = firstNonEmpty(a.Device, a.Serial)
			} else if a.Phase == androidError && status == receiver.StatusIdle {
				source = "android"
				status = receiver.StatusIdle
				reason = a.Error
			}
		}
		body := apiState{
			Status:      statusName(status),
			Reason:      reason,
			Source:      source,
			Name:        info.Name,
			IP:          ipCache.get(),
			Port:        port,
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
			TargetWidth:     cfg.Width,
			TargetHeight:    cfg.Height,
			MaxFPS:          cfg.MaxFPS,
			DecoderMode:     cfg.DecoderMode,
			ColorRange:      cfg.ColorRange,
			ScaleFilter:     cfg.ScaleFilter,
			AudioBuffer:     cfg.AudioBuffer,
			AudioDevice:     audioDevices.selected(),
			RequireApproval: cfg.RequireApproval,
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
		if recv != nil {
			body.AudioLateDrop = recv.AudioLateDropped()
			diag := recv.AudioDiagnostics()
			body.AudioDataRx = diag.DataRx
			body.AudioControlRx = diag.ControlRx
			body.AudioPeerDrops = diag.PeerDrops
			body.AudioShortDrops = diag.ShortDrops
			body.AudioSourceDrops = diag.SourceDrops
			body.AudioControlRTPDrops = diag.ControlRTPDrops
			if pending := sanitizePendingSenders(recv.PendingSenders()); len(pending) > 0 {
				first := pending[0]
				body.PendingSender = &first
				body.PendingSenders = pending
			}
			if np := recv.NowPlaying(); !np.Empty() {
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
		if rec != nil {
			recording := rec.Status()
			body.Recording = &recording
			replay := rec.ReplayStatus()
			body.ReplayEnabled = replay.Enabled
			body.ReplayAvailable = replay.Available
			body.ReplayBufferedSeconds = replay.BufferedSeconds
			body.ReplaySaving = replay.Saving
		}
		if live != nil {
			body.ObsURL = live.URL()
			body.ObsClients = live.Clients()
		}
		if srtOut != nil {
			s := srtAPI.snapshot()
			body.SRTURL = s.URL
			body.SRTPort = s.Port
			body.SRTClients = s.Clients
			body.SRTError = s.Error
			body.SRTEncrypted = s.Encrypted
			body.SRTMaxClients = s.MaxClients
			body.SRTBindAddress = s.BindAddress
		}
		if mdnsStatus != nil {
			ms := mdnsStatus()
			body.MDNSAdvertising = ms.Advertising
			body.MDNSWatching = ms.Watching
			body.MDNSInterface = ms.Interface
			body.MDNSIPv4 = append([]string(nil), ms.IPv4...)
			body.MDNSIPv6 = append([]string(nil), ms.IPv6...)
			body.MDNSLastError = ms.LastError
			body.MDNSRetrying = ms.Retrying
		}
		if cfg != nil {
			body.BroadcastInterface = cfg.BroadcastInterface
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(body); err != nil {
			log.Printf("api: encode: %v", err)
		}
	})

	// POST /api/quit asks the receiver to shut down gracefully: the UI uses it
	// instead of killing the child so the mDNS goodbye goes out and any
	// recording is finalized. It answers first, then signals Main's shutdown
	// path (the same one a stop signal takes) once the response has left.
	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if quit != nil {
			go func() {
				// Give the response a moment to reach the UI before Main's
				// deferred shutdown closes the API listener.
				time.Sleep(quitFlushDelay)
				select {
				case quit <- struct{}{}:
				default:
				}
			}()
		}
	})

	mux.HandleFunc("/api/artwork", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if recv == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		data, mime := recv.Artwork()
		if len(data) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if mime == "" {
			mime = "application/octet-stream"
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/api/disconnect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// One disconnect button serves both sources: an Android session ends
		// without touching the AirPlay pairing, and vice versa.
		if am != nil && am.Active() {
			am.Stop()
		} else if recv != nil {
			recv.Disconnect()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	if am != nil {
		mux.HandleFunc("/api/android/devices", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			defer cancel()
			devices, err := am.Devices(ctx)
			type deviceJSON struct {
				Serial string `json:"serial"`
				State  string `json:"state"`
				Model  string `json:"model"`
			}
			resp := struct {
				Devices []deviceJSON `json:"devices"`
				Error   string       `json:"error,omitempty"`
			}{Devices: []deviceJSON{}}
			if err != nil {
				resp.Error = err.Error()
			}
			for _, d := range devices {
				resp.Devices = append(resp.Devices, deviceJSON{Serial: d.Serial, State: d.State, Model: d.Model})
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(resp)
		})

		mux.HandleFunc("/api/android/wireless", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var req struct {
				Address string `json:"address"`
			}
			if !decodeAPIJSON(w, r, &req) {
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			if err := am.Wireless(ctx, req.Address); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		mux.HandleFunc("/api/android/mdns", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			defer cancel()
			services, err := am.MdnsServices(ctx)
			type serviceJSON struct {
				Name    string `json:"name"`
				Type    string `json:"type"`
				Address string `json:"address"`
			}
			resp := struct {
				Services []serviceJSON `json:"services"`
				Error    string        `json:"error,omitempty"`
			}{Services: []serviceJSON{}}
			if err != nil {
				resp.Error = err.Error()
			}
			for _, svc := range services {
				resp.Services = append(resp.Services, serviceJSON{Name: svc.Name, Type: svc.Type, Address: svc.Address})
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(resp)
		})

		mux.HandleFunc("/api/android/pair", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var req struct {
				Address string `json:"address"`
				Code    string `json:"code"`
			}
			if !decodeAPIJSON(w, r, &req) {
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			guid, err := am.Pair(ctx, req.Address, req.Code)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(struct {
				OK   bool   `json:"ok"`
				GUID string `json:"guid,omitempty"`
			}{OK: true, GUID: guid})
		})

		mux.HandleFunc("/api/android/connect", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var req struct {
				Serial     string `json:"serial"`
				MaxSize    int    `json:"maxSize"`
				MaxFPS     int    `json:"maxFps"`
				BitRate    int    `json:"bitRate"`
				KeepActive bool   `json:"keepActive"`
				// ClipboardSync syncs text between the PC and the device's
				// clipboard; omitted (older clients) means on.
				ClipboardSync *bool `json:"clipboardSync"`
			}
			if !decodeAPIJSON(w, r, &req) {
				return
			}
			clipboardSync := true
			if req.ClipboardSync != nil {
				clipboardSync = *req.ClipboardSync
			}
			opt := scrcpy.Options{
				MaxSize:       req.MaxSize,
				Audio:         true,
				MaxFPS:        req.MaxFPS,
				BitRate:       req.BitRate,
				KeepActive:    req.KeepActive,
				ClipboardSync: clipboardSync,
				Logf:          func(format string, args ...any) { log.Printf("android: "+format, args...) },
			}
			if err := am.Connect(req.Serial, opt); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		mux.HandleFunc("/api/android/disconnect", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			am.Stop()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		// Android input: the original format is one event at the top level;
		// {"events":[...]} carries an ordered batch of up to
		// maxAndroidInputBatch events. A batch stops at the first event the
		// session rejects and reports that error.
		mux.HandleFunc("/api/android/input", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			events, batch, ok := decodeAndroidInputRequest(w, r)
			if !ok {
				return
			}
			var err error
			if batch {
				err = am.InputBatch(events)
			} else {
				err = am.Input(events[0])
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		// Blank or restore the phone panel while the session stays live.
		// A dedicated endpoint (not the fire-and-forget input queue) lets the
		// UI report failures and keeps the toggle state authoritative.
		mux.HandleFunc("/api/android/display", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var req struct {
				On *bool `json:"on"`
			}
			if !decodeAPIJSON(w, r, &req) {
				return
			}
			if req.On == nil {
				http.Error(w, "missing 'on'", http.StatusBadRequest)
				return
			}
			if err := am.SetDisplayPower(*req.On); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		// Files dropped on the Android window: copy each into the phone's
		// Download folder over adb and ask the media scanner to index it. The
		// answer lists what succeeded and what failed per file.
		mux.HandleFunc("/api/android/push", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var req struct {
				Paths []string `json:"paths"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAndroidPushBody))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
				return
			}
			if len(req.Paths) == 0 {
				http.Error(w, "missing 'paths'", http.StatusBadRequest)
				return
			}
			if len(req.Paths) > maxAndroidPushFiles {
				http.Error(w, fmt.Sprintf("一次最多傳送 %d 個檔案", maxAndroidPushFiles), http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), androidPushTimeout)
			defer cancel()
			res, err := am.PushFiles(ctx, req.Paths)
			if err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(struct {
				OK bool `json:"ok"`
				androidPushResult
			}{OK: true, androidPushResult: res})
		})
	}

	mux.HandleFunc("/api/pairing/trust/reset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if recv == nil {
			http.Error(w, "receiver unavailable", http.StatusInternalServerError)
			return
		}
		if err := recv.ClearTrustedSenders(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	trustDecision := func(approve bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var req struct {
				Fingerprint string `json:"fingerprint"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&req); err != nil || !trust.ValidFingerprint(req.Fingerprint) {
				http.Error(w, "invalid sender fingerprint", http.StatusBadRequest)
				return
			}
			if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
				http.Error(w, "invalid approval request", http.StatusBadRequest)
				return
			}
			if recv == nil {
				http.Error(w, "receiver unavailable", http.StatusInternalServerError)
				return
			}
			var err error
			if approve {
				err = recv.ApproveSender(req.Fingerprint)
			} else {
				err = recv.RejectSender(req.Fingerprint)
			}
			if err != nil {
				status := http.StatusInternalServerError
				switch {
				case errors.Is(err, receiver.ErrInvalidFingerprint):
					status = http.StatusBadRequest
				case errors.Is(err, receiver.ErrNotPending):
					status = http.StatusNotFound
				}
				http.Error(w, err.Error(), status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}
	mux.HandleFunc("/api/pairing/trust/approve", trustDecision(true))
	mux.HandleFunc("/api/pairing/trust/reject", trustDecision(false))

	// GET /api/pairing/trust lists the enrolled senders with the display
	// metadata recorded when each was approved or last seen. Fingerprints are
	// the only identifying trust material; labels and models come from the
	// remote device.
	mux.HandleFunc("/api/pairing/trust", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if recv == nil {
			http.Error(w, "receiver unavailable", http.StatusInternalServerError)
			return
		}
		type trustedSenderJSON struct {
			Fingerprint string `json:"fingerprint"`
			Label       string `json:"label,omitempty"`
			Model       string `json:"model,omitempty"`
			LastRemote  string `json:"lastRemote,omitempty"`
			FirstSeen   string `json:"firstSeen,omitempty"`
			LastSeen    string `json:"lastSeen,omitempty"`
		}
		senders := make([]trustedSenderJSON, 0, 8)
		for _, sender := range recv.TrustedSenders() {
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
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(struct {
			Senders []trustedSenderJSON `json:"senders"`
		}{Senders: senders})
	})

	// POST /api/pairing/trust/revoke removes one trusted sender. Revoking the
	// sender that owns the active stream drops that stream immediately.
	mux.HandleFunc("/api/pairing/trust/revoke", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Fingerprint string `json:"fingerprint"`
		}
		if !decodeAPIJSON(w, r, &req) {
			return
		}
		if !trust.ValidFingerprint(req.Fingerprint) {
			http.Error(w, "invalid sender fingerprint", http.StatusBadRequest)
			return
		}
		if recv == nil {
			http.Error(w, "receiver unavailable", http.StatusInternalServerError)
			return
		}
		if err := recv.RevokeTrustedSender(req.Fingerprint); err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, receiver.ErrInvalidFingerprint):
				status = http.StatusBadRequest
			case errors.Is(err, receiver.ErrUnknownTrustedSender):
				status = http.StatusNotFound
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	mux.HandleFunc("/api/audio", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Muted  *bool    `json:"muted"`
			Volume *float64 `json:"volume"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if err := decoder.Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if speaker != nil {
			if req.Muted != nil {
				speaker.SetMuted(*req.Muted)
			}
			if req.Volume != nil {
				speaker.SetVolume(*req.Volume)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	mux.HandleFunc("/api/audio/devices", audioDevices.handleList)
	mux.HandleFunc("/api/audio/device", audioDevices.handleSet)
	mux.HandleFunc("/api/srt", srtAPI.handleSet)

	mux.HandleFunc("/api/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if sink == nil {
			http.Error(w, "no active video sink", http.StatusServiceUnavailable)
			return
		}
		outPath, err := sink.SnapshotPNG(shotsDir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"path": outPath})
	})

	// POST /api/record/quality tells the recorder which quality level the next
	// recording will ask for, before any stream starts: the warm encoder of an
	// AirPlay stream is pre-opened at that target, so a recording armed
	// mid-stream adopts it instead of paying a fresh encoder open. The body is
	// {"quality": "high"|"standard"|"small"}; empty means high. An unknown
	// level is refused and leaves the stored preference unchanged.
	mux.HandleFunc("/api/record/quality", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if rec == nil {
			http.Error(w, "錄影器不可用", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			Quality string `json:"quality"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := rec.SetQuality(req.Quality); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	mux.HandleFunc("/api/record/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// The body is optional: {"dir": "D:\\Recordings"} picks the folder
		// chosen in the settings, {"format": "mkv"} keeps the lossless
		// Matroska file instead of converting to MP4, {"quality": "small"}
		// picks the H.264 quality target for re-encoded recordings (high by
		// default), {"name": "clip-{date}"} sets the file name template
		// (see package recname; empty uses MirrPane-{date}-{time}),
		// {"audioOnly": true} records only the soundtrack of a video session
		// (an audio track alone in MP4 or MKV) and {"forceEncode": true} makes
		// a recording that could be copied through unchanged re-encode the
		// pictures at the selected quality ("always use recording quality");
		// an empty body uses the receiver's default recordings folder, the MP4
		// format, high quality, passthrough where possible and the default name.
		var req struct {
			Dir         string `json:"dir"`
			Format      string `json:"format"`
			Quality     string `json:"quality"`
			Name        string `json:"name"`
			AudioOnly   bool   `json:"audioOnly"`
			ForceEncode bool   `json:"forceEncode"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
			return
		}
		if rec == nil {
			http.Error(w, "錄影器不可用", http.StatusServiceUnavailable)
			return
		}
		status, reason, _, _ := state.snapshot()
		liveAirplay := status == receiver.StatusLive
		var androidState apiAndroid
		if am != nil {
			androidState = am.Status()
		}
		liveAndroid := androidState.Phase == androidLive
		if !liveAirplay && !liveAndroid {
			http.Error(w, "目前沒有進行中的鏡像，無法開始錄影", http.StatusConflict)
			return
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
		path, err := rec.Start(opt)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if liveAndroid {
			// scrcpy sends frames only when the screen changes; reset the
			// encoder so a recording on a resting phone gets its first IDR now.
			am.RequestKeyframe()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"path": path})
	})

	mux.HandleFunc("/api/record/stop", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if rec == nil {
			http.Error(w, "錄影器不可用", http.StatusServiceUnavailable)
			return
		}
		if err := rec.Stop(); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	// POST /api/replay/save clips the last seconds of the live mirror stream
	// from the instant-replay ring buffer into a normal recording file. The
	// body is optional: {"seconds":30} picks the window (1..60 s, default 30),
	// {"dir":"D:\\Recordings"} the destination folder (must be absolute; empty
	// uses the receiver's recordings folder), {"format":"mp4"|"mkv"} the
	// container (default mp4), {"quality":"high"|"standard"|"small"} the
	// H.264 target of re-encoded (AirPlay) replay streams (default high) and
	// {"name":"clip-{date}"} the file name template (see package recname; empty
	// uses MirrPane-{date}-{time}). The save is serialized: a second request
	// while one is writing or converting is refused with 409. The answer is
	// {"path":"..."} naming the final playable file; when an MP4 conversion
	// fails the complete Matroska file is returned instead with a "note".
	mux.HandleFunc("/api/replay/save", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Seconds int    `json:"seconds"`
			Dir     string `json:"dir"`
			Format  string `json:"format"`
			Quality string `json:"quality"`
			Name    string `json:"name"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if err := decoder.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if rec == nil {
			http.Error(w, errReplayUnavailable.Error(), http.StatusServiceUnavailable)
			return
		}
		res, err := rec.SaveReplay(replaySaveOptions{
			Seconds: req.Seconds,
			Dir:     req.Dir,
			Format:  req.Format,
			Quality: req.Quality,
			Name:    req.Name,
		})
		if err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, errReplayInvalidInput):
				status = http.StatusBadRequest
			case errors.Is(err, errReplayDisabled), errors.Is(err, errReplayNoLiveStream),
				errors.Is(err, errReplayNotEnough), errors.Is(err, errReplayBusy):
				status = http.StatusConflict
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(res)
	})

	// POST /api/replay/enable turns instant-replay buffering on or off. The
	// body is {"enabled": true|false}. Disabling drops the buffer and retires
	// the AirPlay replay encoder, so no encoding cost is paid while it stays
	// off. The receiver starts with replay enabled (main enables it); this
	// endpoint exists so the settings UI can turn it off.
	mux.HandleFunc("/api/replay/enable", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if req.Enabled == nil {
			http.Error(w, "missing 'enabled'", http.StatusBadRequest)
			return
		}
		if rec == nil {
			http.Error(w, errReplayUnavailable.Error(), http.StatusServiceUnavailable)
			return
		}
		rec.SetReplayEnabled(*req.Enabled)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			OK      bool `json:"ok"`
			Enabled bool `json:"enabled"`
		}{OK: true, Enabled: *req.Enabled})
	})

	return requireLocalHostAndOrigin(mux, token)
}
