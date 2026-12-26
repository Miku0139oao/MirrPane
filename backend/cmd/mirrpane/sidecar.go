package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayd"
	"github.com/Miku0139oao/MirrPane/backend/internal/framefeed"
)

// Phase represents the UI state machine derived from the sidecar lifecycle and
// /api/state responses.
type Phase int

const (
	PhaseBooting Phase = iota
	PhaseWaiting
	PhaseConnecting
	PhaseLive
	PhaseInterrupted
	PhaseFailed
)

func (p Phase) String() string {
	switch p {
	case PhaseBooting:
		return "booting"
	case PhaseWaiting:
		return "waiting"
	case PhaseConnecting:
		return "connecting"
	case PhaseLive:
		return "live"
	case PhaseInterrupted:
		return "interrupted"
	case PhaseFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// PendingSender matches receiver.PendingSender returned inside /api/state.
type PendingSender struct {
	Fingerprint string `json:"fingerprint"`
	Remote      string `json:"remote"`
	AgeSeconds  int64  `json:"ageSeconds"`
	Label       string `json:"label,omitempty"`
	Model       string `json:"model,omitempty"`
}

// ReceiverState matches apiState in backend/cmd/airplayd/state.go.
type ReceiverState struct {
	Status          string  `json:"status"`
	Reason          string  `json:"reason"`
	Source          string  `json:"source"`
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
	UptimeSeconds   float64 `json:"uptimeSeconds"`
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
	// PendingSender is the newest pending request for older builds;
	// PendingSenders lists every pending request, newest first.
	PendingSender   *PendingSender  `json:"pendingSender"`
	PendingSenders  []PendingSender `json:"pendingSenders,omitempty"`
	FPS             float64         `json:"fps"`
	DecodeAvgMs     float64         `json:"decodeAvgMs"`
	DecodeP95Ms     float64         `json:"decodeP95Ms"`
	DownloadAvgMs   float64         `json:"downloadAvgMs"`
	DownloadP95Ms   float64         `json:"downloadP95Ms"`
	ConvertAvgMs    float64         `json:"convertAvgMs"`
	ConvertP95Ms    float64         `json:"convertP95Ms"`
	PublishAvgMs    float64         `json:"publishAvgMs"`
	PublishP95Ms    float64         `json:"publishP95Ms"`
	LagFrames       uint64          `json:"lagFrames"`
	ConsumerAgeMs   float64         `json:"consumerAgeMs"`
	ConsumerAdopted uint64          `json:"consumerAdopted"`
	HWMode          string          `json:"hwMode"`
	GPUZeroCopy     bool            `json:"gpuZeroCopy"`
	AudioOccupancy  float64         `json:"audioOccupancyMs"`
	AudioUnderruns  uint64          `json:"audioUnderruns"`
	AudioHighWater  float64         `json:"audioHighWaterMs"`
	AudioTrims      uint64          `json:"audioTrims"`
	AudioLateDrop   uint64          `json:"audioLateDropped"`

	AudioMaxInFlight     int    `json:"audioMaxInFlight"`
	AudioDeviceErrors    uint64 `json:"audioDeviceErrors"`
	AudioDeviceReopens   uint64 `json:"audioDeviceReopens"`
	AudioDataRx          uint64 `json:"audioDataRx"`
	AudioControlRx       uint64 `json:"audioControlRx"`
	AudioPeerDrops       uint64 `json:"audioPeerDrops"`
	AudioShortDrops      uint64 `json:"audioShortDrops"`
	AudioSourceDrops     uint64 `json:"audioSourceDrops"`
	AudioControlRTPDrops uint64 `json:"audioControlRtpDrops"`

	// Android is the scrcpy session's state, if the receiver exposes one.
	Android *AndroidState `json:"android,omitempty"`

	// Recording is the receiver's screen-recording state, always present on
	// builds that expose it.
	Recording *RecordingState `json:"recording,omitempty"`

	// Instant replay readiness from the receiver's ring buffer:
	// ReplayEnabled is whether buffering is on, ReplayAvailable whether a save
	// can start now, ReplayBufferedSeconds the usable history length (capped
	// at 60 s) and ReplaySaving whether a save is currently writing/converting.
	ReplayEnabled         bool    `json:"replayEnabled"`
	ReplayAvailable       bool    `json:"replayAvailable"`
	ReplayBufferedSeconds float64 `json:"replayBufferedSeconds"`
	ReplaySaving          bool    `json:"replaySaving"`

	// ObsURL is the localhost FLV live stream carrying the native stream (for
	// OBS's Media Source) and ObsClients is how many consumers are connected.
	// ObsURL is empty when the listener could not be started.
	ObsURL     string `json:"obsUrl"`
	ObsClients int    `json:"obsClients"`

	// ObsPlugin reports that the MirrPane OBS plugin is attached and rendering
	// the receiver's shared-memory pictures directly.
	ObsPlugin bool `json:"obsPlugin"`

	// VirtualCamera reports that the MirrPane DirectShow virtual camera is
	// attached and pulling the receiver's shared-memory pictures.
	VirtualCamera bool `json:"virtualCamera"`

	// SRTURL is the srt:// URL of the LAN SRT output, SRTPort its bound UDP
	// port (0 while the output is off), SRTClients how many callers are
	// connected and SRTError why it failed to start.
	SRTURL         string `json:"srtUrl"`
	SRTPort        int    `json:"srtPort"`
	SRTClients     int    `json:"srtClients"`
	SRTError       string `json:"srtError"`
	SRTEncrypted   bool   `json:"srtEncrypted"`
	SRTMaxClients  int    `json:"srtMaxClients"`
	SRTBindAddress string `json:"srtBindAddress"`

	MDNSAdvertising    bool     `json:"mdnsAdvertising"`
	MDNSWatching       bool     `json:"mdnsWatching"`
	MDNSInterface      string   `json:"mdnsInterface"`
	MDNSIPv4           []string `json:"mdnsIpv4"`
	MDNSIPv6           []string `json:"mdnsIpv6"`
	MDNSLastError      string   `json:"mdnsLastError"`
	MDNSRetrying       bool     `json:"mdnsRetrying"`
	BroadcastInterface string   `json:"broadcastInterface"`

	// NowPlaying is the track an audio sender announced. The picture itself is
	// fetched from /api/artwork, keyed by NowPlaying.ArtworkID.
	NowPlaying *NowPlayingState `json:"nowPlaying,omitempty"`
}

// RecordingState mirrors the receiver's apiRecording payload. While a
// recording runs, Path, ElapsedMs and Bytes describe the open file; once it
// ends they describe the saved file, Note carries a failure or reason, and Seq
// counts finished recordings so each ending is announced once. Converting is
// set after an MP4 recording stopped while the finished capture is still being
// converted: Path names the MP4 being written and Seq advances when it ends.
type RecordingState struct {
	Active     bool   `json:"active"`
	Converting bool   `json:"converting,omitempty"`
	Path       string `json:"path,omitempty"`
	ElapsedMs  int64  `json:"elapsedMs,omitempty"`
	Bytes      uint64 `json:"bytes,omitempty"`
	Note       string `json:"note,omitempty"`
	Seq        uint64 `json:"seq,omitempty"`
}

// NowPlayingState mirrors the receiver's apiNowPlaying payload.
type NowPlayingState struct {
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Album       string `json:"album"`
	AlbumArtist string `json:"albumArtist,omitempty"`
	Genre       string `json:"genre,omitempty"`
	ArtworkID   string `json:"artworkId,omitempty"`
	ArtworkType string `json:"artworkType,omitempty"`
}

// AndroidState mirrors the receiver's apiAndroid payload.
type AndroidState struct {
	Phase      string `json:"phase"`
	Reason     string `json:"reason"`
	Error      string `json:"error"`
	Serial     string `json:"serial"`
	Model      string `json:"model"`
	Device     string `json:"device"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	Audio      bool   `json:"audio"`
	DisplayOff bool   `json:"displayOff"`
	// PushTotal, PushDone and PushCurrent describe a file transfer to the
	// phone started from a drop on the Android window: how many files the
	// batch has, how many are on the phone already and the file being sent.
	// Zero/empty when no transfer is running.
	PushTotal   int    `json:"pushTotal"`
	PushDone    int    `json:"pushDone"`
	PushCurrent string `json:"pushCurrent"`
}

// AndroidDevice is one adb device as the receiver lists it.
type AndroidDevice struct {
	Serial string `json:"serial"`
	State  string `json:"state"`
	Model  string `json:"model"`
}

// AndroidMdnsService is one wireless-debugging endpoint adb discovered over
// mDNS: the pairing service behind the code dialog or the connect service
// behind the wireless-debugging switch.
type AndroidMdnsService struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Address string `json:"address"`
}

// AndroidInput is one pointer, key or navigation message forwarded to the
// Android device.
type AndroidInput struct {
	Kind     string  `json:"kind"`
	Action   string  `json:"action,omitempty"`
	X        int     `json:"x,omitempty"`
	Y        int     `json:"y,omitempty"`
	W        int     `json:"w,omitempty"`
	H        int     `json:"h,omitempty"`
	DX       float64 `json:"dx,omitempty"`
	DY       float64 `json:"dy,omitempty"`
	Pressure float64 `json:"pressure,omitempty"`
	Buttons  int     `json:"buttons,omitempty"`
	Keycode  int     `json:"keycode,omitempty"`
	Repeat   int     `json:"repeat,omitempty"`
	Meta     int     `json:"meta,omitempty"`
	Text     string  `json:"text,omitempty"`
}

func defaultReceiverState() ReceiverState {
	return ReceiverState{
		Status:       "idle",
		Volume:       1.0,
		TargetWidth:  1920,
		TargetHeight: 1080,
		MaxFPS:       60,
		DecoderMode:  "auto",
		ColorRange:   "auto",
		ScaleFilter:  "fast",
		AudioBuffer:  "balanced",
	}
}

// Snapshot is an immutable UI state update emitted by Sidecar.
type Snapshot struct {
	Phase   Phase
	State   *ReceiverState
	Error   string
	Message string
	// Runtime marks a PhaseFailed that happened after the receiver had already
	// answered: the process that was serving died or stopped responding, so the
	// screen says 接收器中斷 rather than 啟動失敗.
	Runtime bool
}

// startupEvent is one line of the child's machine-readable startup protocol.
// ffmpeg_setup reports first-run provisioning; api_ready names the localhost
// API port the receiver actually bound and carries the per-launch bearer token
// that every subsequent request must present. The token is never logged.
type startupEvent struct {
	Event   string `json:"event"`
	Message string `json:"message"`
	Done    bool   `json:"done"`
	Failed  bool   `json:"failed"`
	Port    int    `json:"port"`
	Token   string `json:"token,omitempty"`
}

// withLaunchTokenEnv appends the per-launch bearer token to a child process
// environment, copying the base slice so a shared os.Environ array is never
// mutated. An empty token leaves the environment untouched.
func withLaunchTokenEnv(env []string, token string) []string {
	if token == "" {
		return env
	}
	if env == nil {
		env = os.Environ()
	}
	out := append([]string(nil), env...)
	return append(out, airplayd.APITokenEnv+"="+token)
}

// mintAPIToken mints the per-launch bearer token the sidecar hands to its
// receiver child. It returns "" if the system random source fails; the
// receiver then mints its own and announces it in api_ready.
func mintAPIToken() string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// validAPIToken accepts only the base64url shape the receiver generates, so a
// malformed or oversized line cannot inject header bytes.
func validAPIToken(token string) string {
	if len(token) < 16 || len(token) > 256 {
		return ""
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return ""
		}
	}
	return token
}

// Sidecar owns the receiver child process — this same executable re-executed
// with airplayd.SelfExecArg — and communicates with it over its localhost HTTP
// API.
type Sidecar struct {
	installDir string
	// mapping is the shared-memory section name handed to the child with -shm.
	// Set it before Start; a change applies from the next launch.
	mapping    string
	onSnapshot func(Snapshot)

	// lifecycleMu serialises Start, Stop, Restart and Close, so two goroutines
	// asking for a restart can never launch two receivers or lose one process.
	lifecycleMu sync.Mutex
	emitMu      sync.Mutex

	mu sync.Mutex
	// gen identifies the current launch. Goroutines capture it when they are
	// spawned and every emission checks it, so a poll or stdout line from a
	// previous process is dropped instead of overwriting the new run's state.
	gen uint64
	// closed is set by Close and makes Start a permanent no-op.
	closed     bool
	cmd        *exec.Cmd
	waitDone   chan struct{}
	pollDone   chan struct{}
	stdoutDone chan struct{}
	cancel     context.CancelFunc
	launchCtx  context.Context
	baseURL    string
	// token is the per-launch bearer token from api_ready. It lives only in
	// memory, is cleared on launch/stop/exit and is never logged.
	token        string
	pollClient   *http.Client
	postClient   *http.Client
	lastProgress time.Time
	// launchAt bounds the whole startup, so steady provisioning progress cannot
	// keep the UI waiting past the backend's own setup cap.
	launchAt     time.Time
	stopped      bool
	everReached  bool
	runtimeSetup bool
	startupError string
	// failureReported keeps a terminal failure from being announced once per
	// tick: a failed ffmpeg_setup, an unreachable startup or a dead process is
	// reported once, and a repeat timeout or the following exit must not
	// replace it. A successful poll clears it, so a later exit is still
	// reported after the backend has recovered.
	failureReported bool
	failureShown    bool
	pollTrigger     chan struct{}
}

// NewSidecar creates a sidecar controller rooted at installDir.
func NewSidecar(installDir string, onSnapshot func(Snapshot)) *Sidecar {
	return &Sidecar{
		installDir: installDir,
		onSnapshot: onSnapshot,
		pollClient: &http.Client{Timeout: 700 * time.Millisecond},
		postClient: &http.Client{Timeout: 2 * time.Second},
	}
}

func (s *Sidecar) InstallDir() string { return s.installDir }
func (s *Sidecar) LogPath() string    { return filepath.Join(s.installDir, "logs", "airplayd.log") }
func (s *Sidecar) ConfigPath() string { return ConfigPath(s.installDir) }

func (s *Sidecar) emit(snap Snapshot) {
	if s.onSnapshot != nil {
		s.onSnapshot(snap)
	}
}

// emitFor delivers a snapshot only if it belongs to the current launch. Every
// asynchronous producer checks through this, so a poll, stdout line or exit
// report from a previous launch is dropped instead of overwriting the new one.
func (s *Sidecar) emitFor(gen uint64, snap Snapshot) {
	// Keep the eligibility check and delivery in order across poll, startup
	// and exit goroutines. The callback queues work on the UI thread.
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	s.mu.Lock()
	ok := !s.stopped && !s.closed && s.gen == gen
	if snap.Phase == PhaseBooting && s.everReached || snap.Phase == PhaseFailed && !s.failureReported {
		ok = false
	}
	if ok {
		s.failureShown = snap.Phase == PhaseFailed
	}
	s.mu.Unlock()
	if ok {
		s.emit(snap)
	}
}

// Start launches the receiver child and starts polling /api/state: every
// 350ms while idle or live, every 50ms while a connection is in progress, and
// immediately when the receiver publishes a frame or the UI triggers a poll.
func (s *Sidecar) Start() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.stopLocked()
	s.startLocked()
}

// startLocked launches a fresh process. The caller holds lifecycleMu.
func (s *Sidecar) startLocked() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.stopped = false
	s.failureShown = false
	gen := s.gen
	s.mu.Unlock()

	exePath, err := sidecarExecutable(s.installDir)
	if err != nil {
		s.startFailure(gen, fmt.Sprintf("找不到接收器程式：%v", err))
		return
	}

	// The child binds its loopback API on an ephemeral port and announces it
	// with api_ready; the UI never polls a port it guessed for itself. The
	// bearer token is minted here per launch and handed to the child through
	// its environment; a token announced in api_ready replaces it if different.
	launchToken := mintAPIToken()
	cmd := newSidecarCmd(exePath, s.installDir, sidecarArgs(s.installDir, s.mapping))
	cmd.Env = withLaunchTokenEnv(cmd.Env, launchToken)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.startFailure(gen, fmt.Sprintf("無法建立輸出管線：%v", err))
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		s.startFailure(gen, fmt.Sprintf("無法建立錯誤管線：%v", err))
		return
	}

	// Store the launch token before the child can announce another one, so a
	// late stdout line from a receiver that mints its own token is not
	// overwritten by this one after the fact.
	s.mu.Lock()
	s.token = launchToken
	s.mu.Unlock()
	if err := cmd.Start(); err != nil {
		s.startFailure(gen, fmt.Sprintf("無法啟動接收器：%v", err))
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	waitDone := make(chan struct{})
	pollDone := make(chan struct{})
	stdoutDone := make(chan struct{})
	stderrDone := make(chan struct{})
	trigger := make(chan struct{}, 1)

	s.mu.Lock()
	s.cmd = cmd
	s.waitDone = waitDone
	s.pollDone = pollDone
	s.stdoutDone = stdoutDone
	s.cancel = cancel
	s.launchCtx = ctx
	s.baseURL = ""
	if s.token == "" {
		s.token = launchToken
	}
	s.lastProgress = time.Now()
	s.launchAt = s.lastProgress
	s.everReached = false
	s.runtimeSetup = false
	s.startupError = ""
	s.failureReported = false
	s.pollTrigger = trigger
	s.mu.Unlock()

	s.emitFor(gen, Snapshot{Phase: PhaseBooting, Message: "正在啟動接收器…"})

	go func() {
		defer close(stderrDone)
		s.captureStderr(stderr)
	}()

	go func() {
		defer close(stdoutDone)
		s.readStartupStdout(gen, stdout)
	}()

	go func() {
		// Close waitDone only after the exit has been handled, so Stop (and the
		// Start behind it) cannot overtake the failure this launch reports.
		defer close(waitDone)
		// Wait closes StdoutPipe. Drain stdout and stderr before reaping so the
		// UI sees startup errors and a crash stack from the exited child.
		<-stdoutDone
		<-stderrDone
		s.handleExit(gen, cmd.Wait())
	}()

	go func() {
		defer close(pollDone)
		s.pollLoop(ctx, gen, trigger)
	}()
}

// startFailure reports a launch that never got a process running.
func (s *Sidecar) startFailure(gen uint64, msg string) {
	s.mu.Lock()
	if s.gen != gen || s.stopped || s.closed {
		s.mu.Unlock()
		return
	}
	s.failureReported = true
	s.mu.Unlock()
	s.emitFor(gen, Snapshot{Phase: PhaseFailed, Error: msg})
}

// stderrLogPath holds the most recent child stderr (for example an unrecovered
// Go panic stack) because the receiver has no console and otherwise writes it
// to a pipe the UI used to discard.
func (s *Sidecar) stderrLogPath() string {
	return filepath.Join(s.installDir, "logs", "airplayd.stderr.log")
}

const maxCapturedStderr = 64 << 10

// cappedWriter keeps at most left bytes while still accepting the rest, so the
// child's stderr pipe never fills and blocks it.
type cappedWriter struct {
	w    io.Writer
	left int64
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	original := len(p)
	if c.left > 0 {
		if int64(len(p)) > c.left {
			p = p[:c.left]
		}
		n, err := c.w.Write(p)
		c.left -= int64(n)
		if err != nil {
			return n, err
		}
	}
	return original, nil
}

// captureStderr saves the child's stderr to logs/airplayd.stderr.log and drains
// everything beyond the cap so the child can never block writing to the pipe.
func (s *Sidecar) captureStderr(r io.Reader) {
	path := s.stderrLogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		_, _ = io.Copy(io.Discard, r)
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_, _ = io.Copy(io.Discard, r)
		return
	}
	defer f.Close()
	_, _ = io.Copy(&cappedWriter{w: f, left: maxCapturedStderr}, r)
}

// sidecarExecutable reports the binary to re-execute as the receiver. In a
// packaged install that is this process's own executable. A development build
// launched with -install-dir pointing at an unpacked folder uses the packaged
// MirrPane.exe there instead, so the receiver and its FFmpeg runtime match the
// installation under test.
func sidecarExecutable(installDir string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if strings.EqualFold(filepath.Dir(self), installDir) {
		return self, nil
	}
	installed := filepath.Join(installDir, "MirrPane.exe")
	if info, err := os.Stat(installed); err == nil && info.Mode().IsRegular() {
		return installed, nil
	}
	return self, nil
}

// sidecarArgs builds the child command line. The first argument re-executes
// this same executable in receiver mode; the rest are the receiver's own
// flags. The API port is left to the child (0) and learned from its api_ready
// line, so there is no window where the UI probes a port another process can
// take before the receiver binds. -shm is only passed when the UI names a
// mapping, so an empty mapping keeps the receiver's own default.
func sidecarArgs(installDir, mapping string) []string {
	args := []string{
		airplayd.SelfExecArg,
		"-api-port", "0",
		"-data", filepath.Join(installDir, "config"),
		"-log", filepath.Join(installDir, "logs", "airplayd.log"),
		"-parent-pid", strconv.Itoa(os.Getpid()),
	}
	if mapping != "" {
		args = append(args, "-shm", mapping)
	}
	return args
}

// newSidecarCmd builds the child process. It is a variable so tests can run a
// fake receiver in place of the re-executed executable.
var newSidecarCmd = func(exePath, dir string, args []string) *exec.Cmd {
	cmd := exec.Command(exePath, args...)
	cmd.Dir = dir
	configureSidecarProcess(cmd)
	return cmd
}

func (s *Sidecar) readStartupStdout(gen uint64, r io.Reader) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		s.handleStartupLine(gen, scanner.Text())
	}
}

// handleStdoutLine processes a startup line for the current launch.
func (s *Sidecar) handleStdoutLine(line string) {
	s.mu.Lock()
	gen := s.gen
	s.mu.Unlock()
	s.handleStartupLine(gen, line)
}

func (s *Sidecar) handleStartupLine(gen uint64, line string) {
	s.mu.Lock()
	if s.stopped || s.closed || s.gen != gen {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	var ev startupEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return
	}

	switch ev.Event {
	case "ffmpeg_setup":
		message := ev.Message
		if message == "" {
			if !ev.Failed {
				return
			}
			// A failed step always names itself on the failure screen, even if
			// the backend could not supply a message (as with an instance-lock
			// conflict detected before any setup output).
			message = "接收器無法啟動"
		}
		s.mu.Lock()
		if s.stopped || s.closed || s.gen != gen {
			s.mu.Unlock()
			return
		}
		// The decoder opens in the background after the API has answered, so
		// a failure can still arrive then; it is reported as a runtime failure
		// with its message. Progress lines after the API answered are ignored.
		ever := s.everReached
		if ever && !ev.Failed {
			s.mu.Unlock()
			return
		}
		report := false
		if ev.Failed {
			s.startupError = message
			if !s.failureReported {
				s.failureReported = true
				report = true
			}
			s.mu.Unlock()
			if report {
				s.emitFor(gen, Snapshot{Phase: PhaseFailed, Error: message, Runtime: ever})
			}
			return
		}
		// Every progress line is a sign of life: a long FFmpeg download must
		// extend the idle deadline rather than trip it after 11 minutes.
		// Once a terminal failure was shown, a stray line must not replace it
		// with a booting screen for the process that is about to exit.
		s.runtimeSetup = !ev.Done
		s.lastProgress = time.Now()
		show := !s.failureReported
		trigger := s.pollTrigger
		s.mu.Unlock()

		if show {
			s.emitFor(gen, Snapshot{Phase: PhaseBooting, Message: message})
		}
		signalPoll(trigger)

	case "api_ready":
		s.mu.Lock()
		if s.stopped || s.closed || s.gen != gen || s.everReached {
			s.mu.Unlock()
			return
		}
		// The port the child bound is the only address worth polling; there is
		// no earlier, guessed endpoint that another process could occupy.
		if ev.Port > 0 && ev.Port <= 65535 {
			s.baseURL = fmt.Sprintf("http://127.0.0.1:%d", ev.Port)
		}
		// Keep an already stored token if a duplicate line omits it; only a
		// well-formed value replaces it.
		if token := validAPIToken(ev.Token); token != "" {
			s.token = token
		}
		trigger := s.pollTrigger
		s.mu.Unlock()
		signalPoll(trigger)
	}
}

func signalPoll(ch chan<- struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Poll intervals for /api/state. The live interval keeps idle CPU low; while
// the receiver reports a connection in progress the poll runs faster so the
// switch to the live screen is not delayed by a full interval.
const (
	pollInterval           = 350 * time.Millisecond
	pollIntervalConnecting = 50 * time.Millisecond
	frameWatchRetry        = 100 * time.Millisecond
)

func (s *Sidecar) pollLoop(ctx context.Context, gen uint64, trigger chan struct{}) {
	var watchCancel context.CancelFunc
	stopWatch := func() {
		if watchCancel != nil {
			watchCancel()
			watchCancel = nil
		}
	}
	defer stopWatch()
	// A frame-arrival watcher wakes the poll as soon as the receiver publishes
	// a picture, so the first frame of a session is noticed within a
	// millisecond instead of at the next periodic poll. It runs only while the
	// receiver is not live: once live, every frame would otherwise trigger a
	// poll.
	apply := func(delay time.Duration, live bool) time.Duration {
		if live || s.mapping == "" {
			stopWatch()
		} else if watchCancel == nil {
			var wctx context.Context
			wctx, watchCancel = context.WithCancel(ctx)
			go s.watchFrames(wctx, gen, trigger)
		}
		return delay
	}
	delay, live := s.tickFor(ctx, gen)
	timer := time.NewTimer(apply(delay, live))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			delay, live = s.tickFor(ctx, gen)
			timer.Reset(apply(delay, live))
		case <-trigger:
			delay, live = s.tickFor(ctx, gen)
			delay = apply(delay, live)
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(delay)
		}
	}
}

// watchFrames waits on the shared-memory frame wake event and triggers a
// state poll whenever the receiver publishes a picture. It runs until its
// context is cancelled (the receiver turned live, or the launch ended).
func (s *Sidecar) watchFrames(ctx context.Context, gen uint64, trigger chan<- struct{}) {
	name := s.mapping
	if name == "" {
		name = framefeed.DefaultMappingName
	}
	var reader *framefeed.Reader
	defer func() {
		if reader != nil {
			_ = reader.Close()
		}
	}()
	for {
		if ctx.Err() != nil {
			return
		}
		if reader == nil {
			r, err := framefeed.Open(name)
			if err != nil {
				// The receiver creates the section during startup; retry until
				// it exists or the watcher is stopped.
				select {
				case <-ctx.Done():
					return
				case <-time.After(frameWatchRetry):
				}
				continue
			}
			reader = r
		}
		if reader.Wait(500 * time.Millisecond) {
			s.mu.Lock()
			current := !s.stopped && !s.closed && s.gen == gen
			s.mu.Unlock()
			if !current {
				return
			}
			signalPoll(trigger)
		}
	}
}

func (s *Sidecar) triggerPoll() {
	s.mu.Lock()
	ch := s.pollTrigger
	idle := s.stopped || s.closed
	s.mu.Unlock()
	if idle {
		return
	}
	signalPoll(ch)
}

// tick polls the current launch once.
func (s *Sidecar) tick(ctx context.Context) {
	s.mu.Lock()
	gen := s.gen
	s.mu.Unlock()
	s.tickFor(ctx, gen)
}

// tickFor polls the current launch once and reports the delay before the next
// poll and whether the receiver is live.
func (s *Sidecar) tickFor(ctx context.Context, gen uint64) (time.Duration, bool) {
	s.mu.Lock()
	live := !s.stopped && !s.closed && s.gen == gen
	baseURL := s.baseURL
	token := s.token
	s.mu.Unlock()
	if !live {
		return pollInterval, false
	}
	if baseURL == "" {
		// The child has not announced its API yet. Keep the startup deadline
		// running instead of polling a port we do not know.
		s.handlePollError(gen)
		return pollInterval, false
	}

	reqCtx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/api/state", nil)
	if err != nil {
		return pollInterval, false
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.pollClient.Do(req)
	if err != nil {
		s.handlePollError(gen)
		return pollInterval, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		s.handlePollError(gen)
		return pollInterval, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		s.handlePollError(gen)
		return pollInterval, false
	}

	state := defaultReceiverState()
	if err := json.Unmarshal(body, &state); err != nil {
		s.handlePollError(gen)
		return pollInterval, false
	}

	s.mu.Lock()
	live = !s.stopped && !s.closed && s.gen == gen
	if live {
		s.everReached = true
		s.lastProgress = time.Now()
		s.startupError = ""
		s.runtimeSetup = false
		// A state now proves the process answers, so an earlier "no response"
		// failure has been recovered from: a later exit must be reported
		// instead of being deduplicated against that stale failure.
		s.failureReported = false
	}
	s.mu.Unlock()
	if !live {
		return pollInterval, false
	}

	phase := phaseFromStatus(state.Status)
	s.emitFor(gen, Snapshot{Phase: phase, State: &state})
	if phase == PhaseConnecting {
		return pollIntervalConnecting, false
	}
	return pollInterval, phase == PhaseLive
}

// FetchArtwork downloads the current track's cover picture from the receiver.
// It returns nil bytes when the receiver no longer holds one. The caller runs it
// off the UI thread.
func (s *Sidecar) FetchArtwork() ([]byte, error) {
	s.mu.Lock()
	base := s.baseURL
	token := s.token
	stopped := s.stopped || s.closed
	s.mu.Unlock()
	if base == "" || stopped {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/artwork", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.pollClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("artwork: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return data, nil
}

// Startup deadlines. The backend provisions FFmpeg under a 30-minute cap and
// reports progress while it downloads; the UI mirrors that cap instead of
// failing a working download after a fixed 11 minutes.
const (
	startupIdleDeadline  = 11 * time.Minute // no setup progress for this long
	startupTotalDeadline = 30 * time.Minute // whole provisioning step
	apiReadyDeadline     = 8 * time.Second  // after setup hands over to the API
)

func (s *Sidecar) handlePollError(gen uint64) {
	s.mu.Lock()
	deadline := apiReadyDeadline
	if !s.everReached && s.runtimeSetup {
		deadline = startupIdleDeadline
	}
	stalled := time.Since(s.lastProgress) > deadline
	timedOut := !s.everReached && time.Since(s.launchAt) > startupTotalDeadline
	if s.stopped || s.closed || s.gen != gen || s.failureReported || (!stalled && !timedOut) {
		s.mu.Unlock()
		return
	}
	s.failureReported = true
	ever := s.everReached
	msg := s.startupError
	switch {
	case ever:
		msg = "接收器已停止回應，正在重新連線…"
	case msg == "" && timedOut && !stalled:
		msg = "接收器啟動逾時（30 分鐘）"
	case msg == "":
		msg = "接收器沒有回應"
	}
	s.mu.Unlock()
	s.emitFor(gen, Snapshot{Phase: PhaseFailed, Error: msg, Runtime: ever})
}

// handleExit turns a child exit into the right UI state. A process that dies
// before the API ever answered is a startup failure; one that dies after the
// first successful poll is an unexpected exit, and it must be surfaced rather
// than leaving the UI on a stale "live" picture. An exit Stop asked for is
// ignored.
func (s *Sidecar) handleExit(gen uint64, waitErr error) {
	s.mu.Lock()
	if s.gen != gen || s.stopped || s.closed {
		s.mu.Unlock()
		return
	}
	ever := s.everReached
	startupErr := s.startupError
	// A timeout may have reserved a failure but not yet delivered it. An exit
	// invalidates that pending notification, so it must deliver one itself.
	report := !s.failureShown || ever
	s.failureReported = true
	// Nothing can answer on this launch any more. Advance the generation so an
	// in-flight poll cannot publish state after the failure, and stop polling.
	// The failure is emitted under the new generation, so a restart that has
	// already moved on drops it instead of showing it over the new run.
	s.gen++
	deadGen := s.gen
	s.baseURL = ""
	s.token = ""
	cancel := s.cancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if !report {
		return
	}

	msg := startupErr
	if msg == "" {
		code := -1
		if waitErr == nil {
			code = 0
		} else {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				code = exitErr.ExitCode()
			}
		}
		if ever {
			msg = fmt.Sprintf("接收器意外結束（代碼 %d）", code)
		} else {
			msg = fmt.Sprintf("接收器結束了（代碼 %d）", code)
		}
	}
	s.emitFor(deadGen, Snapshot{Phase: PhaseFailed, Error: msg, Runtime: ever})
}

func phaseFromStatus(status string) Phase {
	switch status {
	case "live":
		return PhaseLive
	case "interrupted":
		return PhaseInterrupted
	case "connecting":
		return PhaseConnecting
	default:
		return PhaseWaiting
	}
}

func (s *Sidecar) postJSON(path string, payload any, out any) error {
	return s.requestJSON(http.MethodPost, path, payload, out, 2*time.Second)
}

// ErrNotRunning is returned by Sidecar API calls while no receiver process is
// serving requests: it is still starting, stopped or failed. Callers that
// apply settings optimistically (the audio resync once the receiver answers)
// ignore it instead of showing an error.
var ErrNotRunning = errors.New("sidecar is not running")

func (s *Sidecar) requestJSON(method, path string, payload any, out any, timeout time.Duration) error {
	s.mu.Lock()
	if s.stopped || s.closed || s.baseURL == "" {
		s.mu.Unlock()
		return ErrNotRunning
	}
	gen := s.gen
	baseURL := s.baseURL
	token := s.token
	launchCtx := s.launchCtx
	s.mu.Unlock()

	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}

	if launchCtx == nil {
		launchCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(launchCtx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if payload != nil || method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}

	client := s.postClient
	if timeout > 2*time.Second {
		client = &http.Client{Timeout: timeout + 2*time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(respBytes))
		if msg == "" {
			msg = resp.Status
		}
		return errors.New(msg)
	}

	// A restart between sending and reading means the answer may describe a
	// process that is already gone; do not report success for it.
	s.mu.Lock()
	current := s.gen == gen && !s.stopped && !s.closed
	s.mu.Unlock()
	if !current {
		return errors.New("接收器已重新啟動")
	}

	if out != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return err
		}
	}
	return nil
}

// Disconnect drops the active mirroring session and returns to waiting.
func (s *Sidecar) Disconnect() error {
	err := s.postJSON("/api/disconnect", nil, nil)
	s.triggerPoll()
	return err
}

// AndroidDevices lists what adb sees. A missing adb is returned as an error
// whose text the UI can show as installation guidance.
func (s *Sidecar) AndroidDevices() ([]AndroidDevice, error) {
	var resp struct {
		Devices []AndroidDevice `json:"devices"`
		Error   string          `json:"error"`
	}
	if err := s.requestJSON(http.MethodGet, "/api/android/devices", nil, &resp, 12*time.Second); err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return resp.Devices, errors.New(resp.Error)
	}
	return resp.Devices, nil
}

// AndroidConnect starts a scrcpy session; the UI follows its phase through
// the polled receiver state. keepActive asks the server to keep the device
// awake for the session (the user's 連線期間保持手機清醒 setting);
// clipboardSync turns on two-way clipboard sync for the session.
func (s *Sidecar) AndroidConnect(serial string, maxSize, maxFPS, bitRate int, keepActive, clipboardSync bool) error {
	err := s.requestJSON(http.MethodPost, "/api/android/connect", map[string]any{
		"serial": serial, "maxSize": maxSize, "maxFps": maxFPS, "bitRate": bitRate,
		"keepActive": keepActive, "clipboardSync": clipboardSync,
	}, nil, 6*time.Second)
	s.triggerPoll()
	return err
}

// AndroidPushResult reports what a drag-and-drop transfer sent to the phone:
// the file names copied into its Download folder and the files that failed.
type AndroidPushResult struct {
	Pushed    []string             `json:"pushed"`
	Failed    []AndroidPushFailure `json:"failed"`
	Installed []string             `json:"installed,omitempty"`
	Renamed   []AndroidPushRename  `json:"renamed,omitempty"`
}

// AndroidPushRename reports a dropped file stored under a numbered name
// because an earlier file in the same drop used the same name.
type AndroidPushRename struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// AndroidPushFailure is one file a transfer could not deliver.
type AndroidPushFailure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// AndroidPushFiles copies files dropped on the Android window to the phone's
// Download folder. The receiver answers once every file has been tried, which
// can take a while for large files, so the timeout is generous.
func (s *Sidecar) AndroidPushFiles(paths []string) (AndroidPushResult, error) {
	var res AndroidPushResult
	err := s.requestJSON(http.MethodPost, "/api/android/push", map[string]any{"paths": paths}, &res, 10*time.Minute)
	s.triggerPoll()
	return res, err
}

// AndroidPair performs wireless-debugging pairing with the device's code and
// returns the pairing guid (the device's mDNS instance name) when adb reports
// one; the guid matches the _adb-tls-connect service so the caller can
// auto-connect the device it just paired.
func (s *Sidecar) AndroidPair(address, code string) (string, error) {
	var resp struct {
		GUID string `json:"guid"`
	}
	err := s.requestJSON(http.MethodPost, "/api/android/pair", map[string]any{
		"address": address, "code": code,
	}, &resp, 25*time.Second)
	s.triggerPoll()
	return resp.GUID, err
}

// AndroidMdns lists the wireless-debugging endpoints adb discovered over
// mDNS. A missing discovery backend is reported as an error the dialog can
// show while keeping the manual entry usable.
func (s *Sidecar) AndroidMdns() ([]AndroidMdnsService, error) {
	var resp struct {
		Services []AndroidMdnsService `json:"services"`
		Error    string               `json:"error"`
	}
	err := s.requestJSON(http.MethodGet, "/api/android/mdns", nil, &resp, 12*time.Second)
	s.triggerPoll()
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return resp.Services, errors.New(resp.Error)
	}
	return resp.Services, nil
}

// AndroidWireless connects to a device already paired over TCP.
func (s *Sidecar) AndroidWireless(address string) error {
	err := s.requestJSON(http.MethodPost, "/api/android/wireless", map[string]any{
		"address": address,
	}, nil, 20*time.Second)
	s.triggerPoll()
	return err
}

// AndroidInput forwards one pointer, key or navigation message.
func (s *Sidecar) AndroidInput(in AndroidInput) error {
	return s.requestJSON(http.MethodPost, "/api/android/input", in, nil, 4*time.Second)
}

// AndroidInputBatch forwards an ordered batch of pointer, key or navigation
// messages in one request, as {"events":[...]}. The receiver applies them in
// order and stops at the first event the device controller rejects, returning
// that error; events applied before it stay applied.
func (s *Sidecar) AndroidInputBatch(events []AndroidInput) error {
	return s.requestJSON(http.MethodPost, "/api/android/input", map[string]any{"events": events}, nil, 4*time.Second)
}

// AndroidDisplayPower blanks or restores the phone panel while the session
// keeps mirroring and accepting input. The resulting state arrives through
// the polled AndroidState.DisplayOff.
func (s *Sidecar) AndroidDisplayPower(on bool) error {
	err := s.requestJSON(http.MethodPost, "/api/android/display", map[string]any{"on": on}, nil, 5*time.Second)
	s.triggerPoll()
	return err
}

// AndroidDisconnect ends the Android session without touching AirPlay.
func (s *Sidecar) AndroidDisconnect() error {
	err := s.requestJSON(http.MethodPost, "/api/android/disconnect", nil, nil, 4*time.Second)
	s.triggerPoll()
	return err
}

// SetAudio updates mute state and/or linear volume [0.0, 1.0].
func (s *Sidecar) SetAudio(muted *bool, volume *float64) error {
	payload := map[string]any{}
	if muted != nil {
		payload["muted"] = *muted
	}
	if volume != nil {
		payload["volume"] = clampFloat(*volume, 0.0, 1.0)
	}
	if len(payload) == 0 {
		return nil
	}
	err := s.postJSON("/api/audio", payload, nil)
	s.triggerPoll()
	return err
}

// AudioDeviceList is the receiver's playback device selection: the names of
// the output devices it can play on, the current system default's name (when
// known) and the device currently selected ("" for the system default).
type AudioDeviceList struct {
	Selected string   `json:"selected"`
	Devices  []string `json:"devices"`
	Default  string   `json:"default"`
}

// AudioDevices lists the receiver's playback devices and selection.
func (s *Sidecar) AudioDevices() (AudioDeviceList, error) {
	var resp AudioDeviceList
	if err := s.requestJSON(http.MethodGet, "/api/audio/devices", nil, &resp, 4*time.Second); err != nil {
		return resp, err
	}
	return resp, nil
}

// SetAudioDevice switches the receiver's playback device; an empty name
// restores the system default. The receiver applies the switch immediately,
// saves it to config.json and returns its updated view.
func (s *Sidecar) SetAudioDevice(name string) (AudioDeviceList, error) {
	var resp AudioDeviceList
	if err := s.postJSON("/api/audio/device", map[string]string{"name": name}, &resp); err != nil {
		return resp, err
	}
	s.triggerPoll()
	return resp, nil
}

// SRTState is the receiver's SRT output state as POST /api/srt reports it.
type SRTState struct {
	Enabled     bool   `json:"enabled"`
	Port        int    `json:"port"`
	URL         string `json:"url"`
	Clients     int    `json:"clients"`
	Encrypted   bool   `json:"encrypted"`
	MaxClients  int    `json:"maxClients"`
	BindAddress string `json:"bindAddress"`
	Error       string `json:"error"`
}

// SetSRT turns the LAN SRT output on or off. The receiver starts or stops
// the listener, saves the choice to config.json and answers with the bound
// port and URL.
func (s *Sidecar) SetSRT(enabled bool) (SRTState, error) {
	return s.SetSRTOptions(enabled, nil, nil, nil)
}

// SetSRTOptions applies optional passphrase, caller limit and bind address
// together with the enabled state; nil leaves that field unchanged.
func (s *Sidecar) SetSRTOptions(enabled bool, passphrase *string, maxClients *int, bindAddress *string) (SRTState, error) {
	payload := map[string]any{"enabled": enabled}
	if passphrase != nil {
		payload["passphrase"] = *passphrase
	}
	if maxClients != nil {
		payload["maxClients"] = *maxClients
	}
	if bindAddress != nil {
		payload["bindAddress"] = *bindAddress
	}
	var resp SRTState
	if err := s.requestJSON(http.MethodPost, "/api/srt", payload, &resp, 10*time.Second); err != nil {
		return resp, err
	}
	s.triggerPoll()
	return resp, nil
}

// TakeSnapshot captures the latest decoded frame to PNG and returns the file path.
func (s *Sidecar) TakeSnapshot() (string, error) {
	var resp struct {
		Path string `json:"path"`
	}
	if err := s.postJSON("/api/snapshot", nil, &resp); err != nil {
		return "", err
	}
	if resp.Path == "" {
		return "", errors.New("snapshot response missing path")
	}
	return resp.Path, nil
}

// RecordStartOptions is the body of POST /api/record/start. AudioOnly records
// only the soundtrack of a video session (an audio-only MP4 or MKV);
// ForceEncode re-encodes the pictures at Quality even for a source that could
// be copied through unchanged ("always use recording quality").
type RecordStartOptions struct {
	Dir         string
	Format      string
	Quality     string
	Name        string
	AudioOnly   bool
	ForceEncode bool
}

// StartRecording begins saving the live mirror stream and returns the path
// the recording will be saved as. dir is the folder chosen in the settings;
// empty uses the receiver's default recordings folder beside the program.
// format is "mp4" (the receiver's default when empty) or "mkv". quality is
// "high" (the receiver's default when empty), "standard" or "small", used
// only for re-encoded recordings. name is the file name template; empty uses
// the receiver's default MirrPane-{date}-{time}. The active state and the
// final result arrive through the polled RecordingState.
func (s *Sidecar) StartRecording(dir, format, quality, name string) (string, error) {
	return s.StartRecordingWithOptions(RecordStartOptions{Dir: dir, Format: format, Quality: quality, Name: name})
}

// StartRecordingWithOptions is StartRecording with the audio-only and
// force-encode options of POST /api/record/start.
func (s *Sidecar) StartRecordingWithOptions(opt RecordStartOptions) (string, error) {
	var resp struct {
		Path string `json:"path"`
	}
	payload := map[string]any{}
	if opt.Dir != "" {
		payload["dir"] = opt.Dir
	}
	if opt.Format != "" {
		payload["format"] = opt.Format
	}
	if opt.Quality != "" {
		payload["quality"] = opt.Quality
	}
	if opt.Name != "" {
		payload["name"] = opt.Name
	}
	if opt.AudioOnly {
		payload["audioOnly"] = true
	}
	if opt.ForceEncode {
		payload["forceEncode"] = true
	}
	var body any
	if len(payload) > 0 {
		body = payload
	}
	err := s.requestJSON(http.MethodPost, "/api/record/start", body, &resp, 5*time.Second)
	s.triggerPoll()
	if err != nil {
		return "", err
	}
	if resp.Path == "" {
		return "", errors.New("record response missing path")
	}
	return resp.Path, nil
}

// SetRecordQuality tells the receiver the configured recording quality so its
// warm H.264 encoder is pre-opened at that quality; a mid-stream AirPlay
// recording then adopts it instead of opening a new encoder. /api/record/start
// still carries the quality and remains authoritative for the recording.
func (s *Sidecar) SetRecordQuality(quality string) error {
	return s.postJSON("/api/record/quality", map[string]string{"quality": quality}, nil)
}

// StopRecording ends the active recording. The receiver finalizes the file
// and reports it through the polled RecordingState (Seq changes).
func (s *Sidecar) StopRecording() error {
	return s.stopRecording(5 * time.Second)
}

// stopRecording is StopRecording with an explicit timeout, for callers that
// cannot wait long (window teardown, receiver restart).
func (s *Sidecar) stopRecording(timeout time.Duration) error {
	err := s.requestJSON(http.MethodPost, "/api/record/stop", nil, nil, timeout)
	s.triggerPoll()
	return err
}

// ReplaySaveOptions is the body of POST /api/replay/save. Seconds is the
// window to keep (1..60; 0 uses the receiver default of 30). Dir is the
// destination folder (empty uses the receiver's recordings folder; when set it
// must be an absolute path). Format is "mp4" (the default) or "mkv". Quality
// is "high" (the default), "standard" or "small", the H.264 target of
// re-encoded (AirPlay) replay streams. Name is the file name template (empty
// uses MirrPane-{date}-{time}); see package recname.
type ReplaySaveOptions struct {
	Seconds int    `json:"seconds,omitempty"`
	Dir     string `json:"dir,omitempty"`
	Format  string `json:"format,omitempty"`
	Quality string `json:"quality,omitempty"`
	Name    string `json:"name,omitempty"`
}

// ReplaySaveResult is the answer of POST /api/replay/save. Path is the final
// playable file: the MP4 normally, or the complete Matroska file when an MP4
// conversion failed (then Format is "mkv" and Note explains why). Format is
// the container actually produced, DurationSeconds the saved clip length and
// Bytes its size.
type ReplaySaveResult struct {
	Path            string  `json:"path"`
	Format          string  `json:"format,omitempty"`
	DurationSeconds float64 `json:"durationSeconds,omitempty"`
	Bytes           uint64  `json:"bytes,omitempty"`
	Note            string  `json:"note,omitempty"`
}

// replaySaveTimeout bounds POST /api/replay/save. A 60 s clip is written to
// Matroska and, for MP4, remuxed with its PCM soundtrack encoded to AAC, which
// takes a couple of seconds on a normal machine; the margin covers a slow disk.
const replaySaveTimeout = 60 * time.Second

// SaveReplay asks the receiver to save the last opt.Seconds of the live mirror
// stream as a recording file. It returns the final playable path; the receiver
// rejects the request when no live stream is active, the ring holds too little
// history for the requested window, or another save is already running.
func (s *Sidecar) SaveReplay(opt ReplaySaveOptions) (ReplaySaveResult, error) {
	var res ReplaySaveResult
	err := s.requestJSON(http.MethodPost, "/api/replay/save", opt, &res, replaySaveTimeout)
	s.triggerPoll()
	if err != nil {
		return ReplaySaveResult{}, err
	}
	if res.Path == "" {
		return ReplaySaveResult{}, errors.New("replay response missing path")
	}
	return res, nil
}

// SetReplayEnabled turns the receiver's instant-replay ring buffer on or off.
// Disabling drops the buffer and stops the AirPlay re-encode path, so no
// encoding cost is paid while replay is off.
func (s *Sidecar) SetReplayEnabled(enabled bool) error {
	err := s.postJSON("/api/replay/enable", map[string]bool{"enabled": enabled}, nil)
	s.triggerPoll()
	return err
}

// RecordingResult reads the receiver's recording state from /api/state. The
// caller uses it right after StopRecording, before the receiver is restarted
// or killed, to learn which file was saved.
func (s *Sidecar) RecordingResult() (*RecordingState, error) {
	var st ReceiverState
	if err := s.requestJSON(http.MethodGet, "/api/state", nil, &st, 2*time.Second); err != nil {
		return nil, err
	}
	return st.Recording, nil
}

// waitRecordingSettled waits until the receiver reports no running MP4
// conversion (or timeout passes) and returns the last state it saw. Callers
// use it before killing the receiver, so a conversion finishes instead of
// being cut off and leaving the Matroska file behind. stop, when not nil,
// ends the wait early once it reports true: a restart worker must not hold a
// closing app for the rest of the grace period.
func (s *Sidecar) waitRecordingSettled(timeout time.Duration, stop func() bool) *RecordingState {
	deadline := time.Now().Add(timeout)
	var last *RecordingState
	failures := 0
	for {
		if stop != nil && stop() {
			return last
		}
		rec, err := s.RecordingResult()
		if err == nil {
			failures = 0
			last = rec
			if rec == nil || !rec.Converting {
				return rec
			}
		} else if failures++; failures >= 3 {
			// The receiver stopped answering; do not sit out the whole wait.
			return last
		}
		if !time.Now().Before(deadline) {
			return last
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// ApproveSender approves a verified pending sender by fingerprint.
func (s *Sidecar) ApproveSender(fingerprint string) error {
	err := s.postJSON("/api/pairing/trust/approve", map[string]string{"fingerprint": fingerprint}, nil)
	s.triggerPoll()
	return err
}

// RejectSender rejects a verified pending sender by fingerprint.
func (s *Sidecar) RejectSender(fingerprint string) error {
	err := s.postJSON("/api/pairing/trust/reject", map[string]string{"fingerprint": fingerprint}, nil)
	s.triggerPoll()
	return err
}

// ResetTrustedSenders clears all remembered trusted senders.
func (s *Sidecar) ResetTrustedSenders() error {
	err := s.postJSON("/api/pairing/trust/reset", nil, nil)
	s.triggerPoll()
	return err
}

// TrustedSender is one enrolled device as GET /api/pairing/trust reports it.
// Label and Model come from the device and are display-only; Fingerprint is
// the trust identity.
type TrustedSender struct {
	Fingerprint string `json:"fingerprint"`
	Label       string `json:"label,omitempty"`
	Model       string `json:"model,omitempty"`
	LastRemote  string `json:"lastRemote,omitempty"`
	FirstSeen   string `json:"firstSeen,omitempty"`
	LastSeen    string `json:"lastSeen,omitempty"`
}

// TrustedSenders lists the receivers' trusted devices with their recorded
// metadata.
func (s *Sidecar) TrustedSenders() ([]TrustedSender, error) {
	var resp struct {
		Senders []TrustedSender `json:"senders"`
	}
	if err := s.requestJSON(http.MethodGet, "/api/pairing/trust", nil, &resp, 4*time.Second); err != nil {
		return nil, err
	}
	if resp.Senders == nil {
		resp.Senders = []TrustedSender{}
	}
	return resp.Senders, nil
}

// RevokeTrustedSender forgets one trusted device. If that device is currently
// mirroring, the receiver ends its session as well.
func (s *Sidecar) RevokeTrustedSender(fingerprint string) error {
	err := s.postJSON("/api/pairing/trust/revoke", map[string]string{"fingerprint": fingerprint}, nil)
	s.triggerPoll()
	return err
}

// LogTail reads recent lines from the end of the log without loading an
// entire long-running receiver log on the UI thread.
func (s *Sidecar) LogTail(lines int) []string {
	if lines <= 0 {
		lines = 12
	}
	all := s.logTailLines()
	if len(all) == 0 {
		return nil
	}
	if len(all) <= lines {
		return all
	}
	return append([]string(nil), all[len(all)-lines:]...)
}

// LogTailText returns the whole recent tail of the log — the same last 128 KiB
// LogTail reads, whole lines only — as one string for the logs dialog's
// 複製全部, which must not stop at the lines the dialog happens to show.
func (s *Sidecar) LogTailText() string {
	return strings.Join(s.logTailLines(), "\r\n")
}

// logTailLines reads the last 128 KiB across the previous run's log (.1),
// the current log and any captured stderr, dropping the partial first line when
// a read starts mid-file, and returns every remaining line.
func (s *Sidecar) logTailLines() []string {
	const maxBytes = 128 << 10
	var data []byte
	truncated := false
	for _, path := range []string{s.LogPath() + ".1", s.LogPath(), s.stderrLogPath()} {
		part, cut := readLogTail(path, maxBytes)
		if len(part) == 0 {
			continue
		}
		if len(data) == 0 {
			truncated = cut
		}
		data = append(data, part...)
		if len(data) > maxBytes {
			data = data[len(data)-maxBytes:]
			truncated = true
		}
	}
	if len(data) == 0 {
		return nil
	}
	if truncated {
		if _, rest, ok := bytes.Cut(data, []byte{'\n'}); ok && len(rest) > 0 {
			data = rest
		}
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func readLogTail(path string, maxBytes int64) ([]byte, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() == 0 {
		return nil, false
	}
	start := max(int64(0), info.Size()-maxBytes)
	data, err := io.ReadAll(io.NewSectionReader(file, start, info.Size()-start))
	if err != nil {
		return nil, false
	}
	return data, start > 0
}

// Restart stops the sidecar if running and starts a fresh instance. Both steps
// happen under one lock, so a concurrent Start or Stop cannot interleave.
func (s *Sidecar) Restart() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.stopLocked()
	s.startLocked()
}

// Stop cancels polling, kills the receiver child if running, and waits for the
// launch's goroutines so no snapshot from it can arrive after Stop returns.
func (s *Sidecar) Stop() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.stopLocked()
}

// Close shuts the sidecar down for good. After Close, Start and Restart do
// nothing, so a restart racing the window teardown cannot leave a receiver
// running with no UI. Close is idempotent and safe to call with a launch in
// flight.
func (s *Sidecar) Close() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.stopLocked()
}

// stopLocked tears down the current launch. The caller holds lifecycleMu.
func (s *Sidecar) stopLocked() {
	s.mu.Lock()
	s.stopped = true
	s.gen++
	baseURL := s.baseURL
	token := s.token
	cancel := s.cancel
	cmd := s.cmd
	waitDone := s.waitDone
	pollDone := s.pollDone
	stdoutDone := s.stdoutDone
	s.cancel = nil
	s.launchCtx = nil
	s.cmd = nil
	s.waitDone = nil
	s.pollDone = nil
	s.stdoutDone = nil
	s.baseURL = ""
	s.token = ""
	s.pollTrigger = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.pollClient.CloseIdleConnections()
	s.postClient.CloseIdleConnections()

	if cmd != nil && cmd.Process != nil {
		// Ask the receiver to quit gracefully first: it sends its mDNS
		// goodbye (so iPhones drop the old entry) and finalizes a recording
		// before exiting. A receiver that does not answer in time is killed.
		if baseURL != "" && requestQuit(baseURL, token) {
			waitClosed(waitDone, time.Now().Add(time.Second))
		}
		_ = cmd.Process.Kill()
	}

	// Join the launch's goroutines so their callbacks cannot outlive the stop.
	// The deadline only matters when a callback is wedged; the generation bump
	// above already keeps any late emission from being shown.
	deadline := time.Now().Add(2 * time.Second)
	waitClosed(waitDone, deadline)
	waitClosed(pollDone, deadline)
	waitClosed(stdoutDone, deadline)
}

// requestQuit asks the receiver to shut down gracefully through its
// loopback-only quit endpoint (mDNS goodbye, final recording flush). It
// presents the launch's bearer token and reports whether the receiver
// accepted the request; the caller then waits a moment for the process to exit
// before falling back to killing it.
func requestQuit(baseURL, token string) bool {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/quit", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitClosed(ch chan struct{}, deadline time.Time) {
	if ch == nil {
		return
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
	}
}
