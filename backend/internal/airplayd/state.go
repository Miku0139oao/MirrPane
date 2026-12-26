package airplayd

import (
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/audio"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/trust"
)

// runtimeState is what the UI asks for over the control channel. It lives beside the
// receiver rather than inside it because the numbers come from three places —
// the protocol state machine, the mirror stream and the frame sink — and the UI
// wants one answer.
// wants one answer.
type runtimeState struct {
	mu      sync.RWMutex
	status  receiver.Status
	reason  string
	sender  string
	started time.Time
}

func newRuntimeState() *runtimeState {
	return &runtimeState{started: time.Now()}
}

// set records a protocol transition. The receiver calls this from whatever
// goroutine handled the request.
func (s *runtimeState) set(status receiver.Status, reason string) {
	s.mu.Lock()
	s.status = status
	s.reason = reason
	s.mu.Unlock()
}

// setSender records which device is mirroring, so the UI can name it.
func (s *runtimeState) setSender(name string) {
	s.mu.Lock()
	s.sender = name
	s.mu.Unlock()
}

func (s *runtimeState) snapshot() (receiver.Status, string, string, time.Duration) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.status, s.reason, s.sender, time.Since(s.started)
}

// apiState is the JSON representation consumed by cmd/mirrpane's ReceiverState.
type apiState struct {
	Status          string  `json:"status"`
	Reason          string  `json:"reason"`
	Source          string  `json:"source,omitempty"`
	Name            string  `json:"name"`
	IP              string  `json:"ip"`
	Port            int     `json:"port"`
	Sender          string  `json:"sender"`
	Width           int     `json:"width"`
	Height          int     `json:"height"`
	VideoFrames     uint64  `json:"videoFrames"`
	AudioFrames     uint64  `json:"audioFrames"`
	Pictures        uint64  `json:"pictures"`
	Dropped         uint64  `json:"dropped"`
	Decoder         string  `json:"decoder"`
	Muted           bool    `json:"muted"`
	Volume          float64 `json:"volume"`
	UptimeSecs      float64 `json:"uptimeSeconds"`
	Version         string  `json:"version"`
	TargetWidth     int     `json:"targetWidth"`
	TargetHeight    int     `json:"targetHeight"`
	MaxFPS          int     `json:"maxFps"`
	DecoderMode     string  `json:"decoderMode"`
	ColorRange      string  `json:"colorRange"`
	ScaleFilter     string  `json:"scaleFilter"`
	AudioBuffer     string  `json:"audioBuffer"`
	AudioDevice     string  `json:"audioDevice,omitempty"`
	RequireApproval bool    `json:"requireApproval"`

	// PendingSender is the first (newest) pending request, kept for older UIs.
	// PendingSenders lists every pending request, newest first.
	PendingSender  *receiver.PendingSender  `json:"pendingSender"`
	PendingSenders []receiver.PendingSender `json:"pendingSenders,omitempty"`

	// Pipeline telemetry. All durations are milliseconds over the last
	// frames.StatsWindow pictures; keys are additive so older app builds keep
	// parsing the body.
	FPS                float64 `json:"fps"`
	DecodeAvgMs        float64 `json:"decodeAvgMs"`
	DecodeP95Ms        float64 `json:"decodeP95Ms"`
	DownloadAvgMs      float64 `json:"downloadAvgMs"`
	DownloadP95Ms      float64 `json:"downloadP95Ms"`
	ConvertAvgMs       float64 `json:"convertAvgMs"`
	ConvertP95Ms       float64 `json:"convertP95Ms"`
	PublishAvgMs       float64 `json:"publishAvgMs"`
	PublishP95Ms       float64 `json:"publishP95Ms"`
	LagFrames          uint64  `json:"lagFrames"`
	ConsumerAgeMs      float64 `json:"consumerAgeMs"`
	ConsumerAdopted    uint64  `json:"consumerAdopted"`
	HWMode             string  `json:"hwMode"`
	GPUZeroCopy        bool    `json:"gpuZeroCopy"`
	AudioOccupancy     float64 `json:"audioOccupancyMs"`
	AudioUnderruns     uint64  `json:"audioUnderruns"`
	AudioHighWater     float64 `json:"audioHighWaterMs"`
	AudioTrims         uint64  `json:"audioTrims"`
	AudioLateDrop      uint64  `json:"audioLateDropped"`
	AudioMaxInFlight   int     `json:"audioMaxInFlight"`
	AudioDeviceErrors  uint64  `json:"audioDeviceErrors"`
	AudioDeviceReopens uint64  `json:"audioDeviceReopens"`

	// Audio UDP socket counters: what each socket carried and why the data
	// path rejected packets. They distinguish "the sender streamed nothing"
	// from "packets arrived and were dropped".
	AudioDataRx          uint64 `json:"audioDataRx"`
	AudioControlRx       uint64 `json:"audioControlRx"`
	AudioPeerDrops       uint64 `json:"audioPeerDrops"`
	AudioShortDrops      uint64 `json:"audioShortDrops"`
	AudioSourceDrops     uint64 `json:"audioSourceDrops"`
	AudioControlRTPDrops uint64 `json:"audioControlRtpDrops"`

	// nowPlaying is the track the owning sender announced for an audio stream.
	// The picture itself is served by the artwork method, keyed by ArtworkID, so the
	// polled state stays small.
	NowPlaying *apiNowPlaying `json:"nowPlaying,omitempty"`

	// Android is the optional scrcpy session's state. Source is "android"
	// while that session owns the display.
	Android *apiAndroid `json:"android,omitempty"`

	// Recording is the screen-recording state. Present when the receiver has
	// a recorder, whether or not a recording is active.
	Recording *apiRecording `json:"recording,omitempty"`

	// Instant replay readiness. ReplayEnabled reports whether the ring buffer
	// is capturing the live stream; ReplayAvailable reports that a save can
	// start now (buffered video with a keyframe anchor); ReplayBufferedSeconds
	// is the usable history length, capped at the ring's 60 s span; ReplaySaving
	// is true while a save request is writing or converting its file.
	ReplayEnabled         bool    `json:"replayEnabled"`
	ReplayAvailable       bool    `json:"replayAvailable"`
	ReplayBufferedSeconds float64 `json:"replayBufferedSeconds"`
	ReplaySaving          bool    `json:"replaySaving"`

	// ObsURL is the localhost FLV live stream carrying the native stream
	// (for OBS's Media Source) and ObsClients how many OBS/FLV consumers are
	// connected (the SRT relay's own connection is reported as SRTClients
	// instead). ObsURL is empty when the listener could not be started.
	ObsURL     string `json:"obsUrl,omitempty"`
	ObsClients int    `json:"obsClients,omitempty"`

	// ObsPlugin reports that the MirrPane OBS plugin is attached and rendering
	// the shared-memory pictures directly.
	ObsPlugin bool `json:"obsPlugin,omitempty"`

	// VirtualCamera reports that the MirrPane DirectShow virtual camera is
	// attached and pulling the shared-memory pictures.
	VirtualCamera bool `json:"virtualCamera,omitempty"`

	// SRTURL is the srt:// URL of the LAN SRT output, SRTPort its bound UDP
	// port (0 while the output is off), SRTClients how many callers are
	// connected and SRTError why it failed to start.
	SRTURL     string `json:"srtUrl,omitempty"`
	SRTPort    int    `json:"srtPort,omitempty"`
	SRTClients int    `json:"srtClients,omitempty"`
	SRTError   string `json:"srtError,omitempty"`
	// SRTEncrypted reports that the SRT listener requires a passphrase;
	// SRTMaxClients is the caller cap (0 = unlimited) and SRTBindAddress the
	// configured listener IP ("" = all interfaces). The passphrase itself is
	// never exposed.
	SRTEncrypted   bool   `json:"srtEncrypted,omitempty"`
	SRTMaxClients  int    `json:"srtMaxClients,omitempty"`
	SRTBindAddress string `json:"srtBindAddress,omitempty"`

	// mDNS advertising state as last reported by the advertiser watchdog.
	MDNSAdvertising bool     `json:"mdnsAdvertising,omitempty"`
	MDNSWatching    bool     `json:"mdnsWatching,omitempty"`
	MDNSInterface   string   `json:"mdnsInterface,omitempty"`
	MDNSIPv4        []string `json:"mdnsIpv4,omitempty"`
	MDNSIPv6        []string `json:"mdnsIpv6,omitempty"`
	MDNSLastError   string   `json:"mdnsLastError,omitempty"`
	MDNSRetrying    bool     `json:"mdnsRetrying,omitempty"`
	// BroadcastInterface is the configured mDNS/network interface selector
	// (interface index or IPv4; empty = automatic).
	BroadcastInterface string `json:"broadcastInterface,omitempty"`
}

// apiNowPlaying mirrors receiver.NowPlayingInfo for the UI.
type apiNowPlaying struct {
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Album       string `json:"album"`
	AlbumArtist string `json:"albumArtist,omitempty"`
	Genre       string `json:"genre,omitempty"`
	ArtworkID   string `json:"artworkId,omitempty"`
	ArtworkType string `json:"artworkType,omitempty"`
}

// firstNonEmpty returns the first value that has content.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// statusName maps the protocol state onto the word the UI switches on.
func statusName(s receiver.Status) string {
	switch s {
	case receiver.StatusConnecting:
		return "connecting"
	case receiver.StatusLive:
		return "live"
	case receiver.StatusInterrupted:
		return "interrupted"
	default:
		return "idle"
	}
}

type receiverControl interface {
	Disconnect()
	ClearTrustedSenders() error
	PendingSenders() []receiver.PendingSender
	ApproveSender(string) error
	RejectSender(string) error
	TrustedSenders() []trust.TrustedSender
	RevokeTrustedSender(string) error
	AudioLateDropped() uint64
	AudioDiagnostics() audio.Diagnostics
	NowPlaying() receiver.NowPlayingInfo
	Artwork() ([]byte, string)
}

// APIStateJSONKeys returns the JSON keys apiState can emit. top lists the
// top-level keys; nested maps each object/list field's JSON key to the keys of
// its element struct. cmd/mirrpane's contract test compares this with its
// ReceiverState so a new receiver-side key cannot silently drop out of the
// sidecar's decoder.
func APIStateJSONKeys() (top []string, nested map[string][]string) {
	nested = make(map[string][]string)
	t := reflect.TypeOf(apiState{})
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name := jsonFieldName(field)
		if name == "" {
			continue
		}
		top = append(top, name)
		if keys := nestedStructKeys(field.Type); keys != nil {
			nested[name] = keys
		}
	}
	return top, nested
}

func jsonFieldName(field reflect.StructField) string {
	tag := field.Tag.Get("json")
	name, _, _ := strings.Cut(tag, ",")
	switch name {
	case "-":
		return ""
	case "":
		return field.Name
	default:
		return name
	}
}

// nestedStructKeys unwraps pointers and slices to the element struct's JSON
// keys. Scalars and slices of scalars return nil.
func nestedStructKeys(t reflect.Type) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	keys := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		if name := jsonFieldName(t.Field(i)); name != "" {
			keys = append(keys, name)
		}
	}
	return keys
}
