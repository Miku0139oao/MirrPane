package scrcpy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
)

//go:embed server/scrcpy-server-v5.0.1.jar
var ServerJar []byte

// ServerVersion is the pinned scrcpy server protocol version.
const ServerVersion = "5.0.1"

const (
	deviceServerPath = "/data/local/tmp/scrcpy-server.jar"
	socketPrefix     = "scrcpy_"

	// panelWriteTimeout bounds the display-power control message. A wedged
	// control socket must never hold Session.Close (and the receiver's Stop)
	// hostage: the v5.0.1 server's CleanUp restores the panel on clean
	// shutdown, so abandoning a timed-out restore loses nothing.
	panelWriteTimeout = time.Second

	// Quality option bounds enforced by NormalizeOptions. Zero means unset.
	minMaxSize = 144
	maxMaxSize = 4096
	minMaxFPS  = 1
	maxMaxFPS  = 120
	minBitRate = 100_000
	maxBitRate = 50_000_000
)

// audioHeaderTimeout bounds how long the asynchronous audio codec header read
// may wait for the server. It is a variable so tests can shorten it.
var audioHeaderTimeout = 10 * time.Second

// NormalizeOptions clamps a session's mirror quality settings to the ranges
// the scrcpy server accepts. Zero and negative values mean "unset": negative
// numbers fold to zero, a positive MaxSize is clamped to [144, 4096] pixels, a
// positive MaxFPS to [1, 120] frames per second, and a positive BitRate to
// [100 kbit/s, 50 Mbit/s]. Every other field is returned unchanged.
func NormalizeOptions(opt Options) Options {
	if opt.MaxSize < 0 {
		opt.MaxSize = 0
	}
	if opt.MaxSize > maxMaxSize {
		opt.MaxSize = maxMaxSize
	} else if opt.MaxSize > 0 && opt.MaxSize < minMaxSize {
		opt.MaxSize = minMaxSize
	}
	if opt.MaxFPS < 0 {
		opt.MaxFPS = 0
	}
	if opt.MaxFPS > maxMaxFPS {
		opt.MaxFPS = maxMaxFPS
	} else if opt.MaxFPS > 0 && opt.MaxFPS < minMaxFPS {
		opt.MaxFPS = minMaxFPS
	}
	if opt.BitRate < 0 {
		opt.BitRate = 0
	}
	if opt.BitRate > maxBitRate {
		opt.BitRate = maxBitRate
	} else if opt.BitRate > 0 && opt.BitRate < minBitRate {
		opt.BitRate = minBitRate
	}
	return opt
}

// Options configures a scrcpy v5.0.1 mirroring session. Start normalizes the
// quality fields with NormalizeOptions: zero (or negative) means the server
// default, and positive values are clamped to the ranges documented there.
type Options struct {
	Serial  string // adb serial from Devices
	MaxSize int    // 0 = device native; positive clamped to [144, 4096] pixels
	MaxFPS  int    // 0 = unlimited; positive clamped to [1, 120] fps
	BitRate int    // bits/s, 0 = scrcpy default; positive clamped to [100 kbit/s, 50 Mbit/s]
	Audio   bool   // request raw PCM audio (48 kHz stereo s16le)
	// KeepActive asks the server to signal user activity periodically so the
	// device does not fall asleep from its screen timeout while mirroring.
	KeepActive bool
	// ClipboardSync enables the device→PC clipboard stream: the server runs
	// its clipboard listener (clipboard_autosync) and reports every new device
	// clipboard text to OnClipboard. PC→device text is sent with
	// Controller.SetClipboard.
	ClipboardSync bool
	// OnClipboard receives the device's clipboard text from the control
	// reader goroutine. Nil drops the text; empty texts are never reported.
	OnClipboard func(text string)
	LogLevel    string // "" = info
	Logf        func(string, ...any)
}

// VideoPacket represents one H.264 Annex-B packet emitted by the scrcpy server.
type VideoPacket struct {
	Data     []byte // H.264 access unit, Annex-B, exactly as the server sent it
	PTS      uint64 // microseconds, as parsed from the packet header
	Config   bool   // SPS/PPS config packet
	Keyframe bool
}

// Info describes the connected Android device and active video stream.
type Info struct {
	DeviceName    string
	Codec         string // "h264"
	Width, Height int
}

// AudioInfo describes the audio stream when audio was requested. scrcpy's raw
// mode delivers 48 kHz stereo signed 16-bit little-endian PCM, which the
// receiver writes to waveOut without decoding.
type AudioInfo struct {
	Codec      string // "raw"
	SampleRate int    // 48000
	Channels   int    // 2
}

// AudioPacket is one chunk of the audio stream: raw PCM or encoded frames.
type AudioPacket struct {
	Data   []byte // PCM s16le when Info().Audio.Codec == "raw"
	PTS    uint64 // microseconds
	Config bool   // codec configuration packet (encoded codecs only)
}

// Session manages an active scrcpy v5.0.1 video + control session.
type Session struct {
	adbClient *adb.Client
	serial    string
	port      int

	videoConn   net.Conn
	videoReader *bufio.Reader
	videoBuf    []byte // grow-only packet buffer reused by ReadVideo
	controlConn net.Conn
	controller  *Controller

	audioConn   net.Conn
	audioReader *bufio.Reader
	audioBuf    []byte // grow-only packet buffer reused by ReadAudio

	// audioMu guards the audio header state published by the asynchronous
	// header read started in Start: audioInfo/audioOK/audioErr and the channel
	// that closes once the header resolved.
	audioMu   sync.RWMutex
	audioInfo AudioInfo
	audioOK   bool
	audioErr  error
	audioDone chan struct{} // closed when the audio header read finished (or audio was not requested)

	infoMu sync.RWMutex
	info   Info

	procCancel context.CancelFunc
	procDone   chan struct{}
	procErr    error

	drainDone chan struct{}
	// onClipboard receives device clipboard texts from the control reader.
	onClipboard func(string)
	// remoteSocket is the localabstract scid tunnel this session created (empty
	// for sessions built directly over connections).
	remoteSocket string

	// displayMu serialises panel-power changes with Close, so a toggle that
	// races the teardown cannot leave the phone dark after the session ends.
	displayMu  sync.Mutex
	displayOff atomic.Bool

	// abortMu guards abortErr, which records why a broken control channel
	// ended the stream; ReadVideo reports it instead of a bare EOF.
	abortMu  sync.Mutex
	abortErr error

	// watchMu guards the session-wide read-deadline watcher armed by the first
	// context ReadVideo/ReadAudio see. The receiver drives both pumps with one
	// run context, so arming it once per session avoids a context.AfterFunc
	// registration (and its allocations) for every packet.
	watchMu   sync.Mutex
	watchDone <-chan struct{}
	watchStop func() bool

	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// Start pushes the embedded scrcpy-server jar, establishes an adb forward tunnel,
// launches app_process, opens video and control sockets in scrcpy v5.0.1 order,
// and completes the initial video handshake (dummy byte, device name, codec &
// session meta). When audio is requested Start returns without waiting for the
// audio codec header: the header is read in the background and reported through
// AudioWait / AudioInfo / AudioErr, so video can start immediately.
func Start(ctx context.Context, client *adb.Client, opt Options) (*Session, error) {
	if client == nil {
		return nil, errors.New("scrcpy: nil adb client")
	}
	if strings.TrimSpace(opt.Serial) == "" {
		return nil, errors.New("scrcpy: empty device serial")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opt = NormalizeOptions(opt)

	logLevel, err := normalizeLogLevel(opt.LogLevel)
	if err != nil {
		return nil, err
	}

	scidHex, err := generateSCID()
	if err != nil {
		return nil, err
	}

	// The jar push, the forward-list snapshot and the tunnel request are
	// independent adb round trips; run them together. Stale-forward cleanup
	// only removes tunnels recorded in MirrPane's own forward registry and runs
	// in the background after this wait, so it never delays the new session.
	remoteSocket := "localabstract:" + socketPrefix + scidHex
	var (
		startWG             sync.WaitGroup
		pushErr, forwardErr error
		listErr             error
		entries             []adb.ForwardEntry
		port                int
	)
	startWG.Add(3)
	go func() { defer startWG.Done(); pushErr = pushServerJar(ctx, client, opt.Serial) }()
	go func() { defer startWG.Done(); entries, listErr = client.ForwardList(ctx, opt.Serial) }()
	go func() {
		defer startWG.Done()
		port, forwardErr = client.Forward(ctx, opt.Serial, "tcp:0", remoteSocket)
	}()
	startWG.Wait()
	if pushErr != nil {
		if forwardErr == nil {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = client.ForwardRemove(rmCtx, opt.Serial, fmt.Sprintf("tcp:%d", port))
			rmCancel()
		}
		return nil, fmt.Errorf("scrcpy: push server jar: %w", pushErr)
	}
	if forwardErr != nil {
		return nil, fmt.Errorf("scrcpy: forward %s: %w", remoteSocket, forwardErr)
	}
	// From here on the new tunnel exists; record it as ours before anything
	// else can fail so teardown forgets it and a later Start may clean it up.
	registerForward(opt.Serial, port, remoteSocket)
	if listErr == nil {
		startStaleForwardCleanup(client, opt.Serial, remoteSocket, entries)
	}

	var (
		videoConn   net.Conn
		audioConn   net.Conn
		controlConn net.Conn
		procCancel  context.CancelFunc
		procDone    chan struct{}
		logBuf      = newLogRing(30)
	)

	cleanup := func() {
		if videoConn != nil {
			_ = videoConn.Close()
		}
		if audioConn != nil {
			_ = audioConn.Close()
		}
		if controlConn != nil {
			_ = controlConn.Close()
		}
		if procCancel != nil {
			procCancel()
		}
		if procDone != nil {
			select {
			case <-procDone:
			case <-time.After(500 * time.Millisecond):
			}
		}
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := client.ForwardRemove(rmCtx, opt.Serial, fmt.Sprintf("tcp:%d", port))
		rmCancel()
		deactivateForward(opt.Serial, port, remoteSocket)
		if err == nil || isForwardNotFound(err) {
			unregisterForward(opt.Serial, port, remoteSocket)
		}
	}

	fail := func(err error) error {
		cleanup()
		if tail := logBuf.Tail(); tail != "" {
			return fmt.Errorf("%w\nserver output:\n%s", err, tail)
		}
		return err
	}

	procCtx, cancel := context.WithCancel(context.Background())
	procCancel = cancel

	args := buildServerArgs(opt, scidHex, logLevel)
	cmd := client.Command(procCtx, args...)
	logWriter := &serverLogWriter{ring: logBuf, logf: opt.Logf}
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter

	if err := cmd.Start(); err != nil {
		return nil, fail(fmt.Errorf("scrcpy: start server: %w", err))
	}

	procDone = make(chan struct{})
	var procErr error
	go func() {
		procErr = cmd.Wait()
		logWriter.Flush()
		close(procDone)
	}()

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	videoConn, err = connectVideoWithRetry(ctx, addr, procDone, func() error { return procErr })
	if err != nil {
		return nil, fail(fmt.Errorf("scrcpy: connect video socket: %w", err))
	}

	// The server accepts one socket per stream in this order: video, audio,
	// control, and only starts the streams once all are connected. Only the
	// first connection carries the dummy byte.
	var audioReader *bufio.Reader
	audioDone := make(chan struct{})
	if opt.Audio {
		audioConn, err = (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fail(fmt.Errorf("scrcpy: connect audio socket: %w", err))
		}
		audioReader = bufio.NewReaderSize(audioConn, 64*1024)
	} else {
		close(audioDone)
	}

	controlConn, err = (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fail(fmt.Errorf("scrcpy: connect control socket: %w", err))
	}
	if tcpConn, ok := controlConn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}

	info, videoReader, err := readHandshake(ctx, videoConn)
	if err != nil {
		return nil, fail(fmt.Errorf("scrcpy: handshake: %w", err))
	}

	sess := &Session{
		adbClient:    client,
		serial:       opt.Serial,
		port:         port,
		videoConn:    videoConn,
		videoReader:  videoReader,
		controlConn:  controlConn,
		controller:   newController(controlConn),
		audioConn:    audioConn,
		audioReader:  audioReader,
		audioDone:    audioDone,
		info:         info,
		procCancel:   procCancel,
		procDone:     procDone,
		drainDone:    make(chan struct{}),
		onClipboard:  opt.OnClipboard,
		remoteSocket: remoteSocket,
	}
	sess.controller.onBroken = sess.abort
	if opt.Audio {
		// Read the audio codec header asynchronously: Start must return as soon
		// as video is live, and a device that never sends the header (or sends
		// an unexpected codec) must not hold the video session hostage. The
		// read is bounded by audioHeaderTimeout and by Close closing the socket.
		go sess.readAudioHeader()
	}

	go sess.drainControl(opt.Logf)

	return sess, nil
}

// NewSessionWithConns builds a session over already-open video and control
// connections with the given stream metadata. Start normally creates these
// itself; the constructor exists for embedding and tests.
func NewSessionWithConns(videoConn, controlConn net.Conn, info Info) *Session {
	audioDone := make(chan struct{})
	close(audioDone) // no audio header is pending on a directly built session
	sess := &Session{
		videoConn:   videoConn,
		videoReader: bufio.NewReaderSize(videoConn, 64*1024),
		controlConn: controlConn,
		controller:  newController(controlConn),
		info:        info,
		audioDone:   audioDone,
		drainDone:   make(chan struct{}),
	}
	sess.controller.onBroken = sess.abort
	if controlConn != nil {
		go sess.drainControl(nil)
	} else {
		close(sess.drainDone)
	}
	return sess
}

func (s *Session) drainControl(logf func(string, ...any)) {
	defer close(s.drainDone)
	if err := drainDeviceMessages(s.controlConn, s.onClipboard); err != nil && !s.closed.Load() {
		if logf != nil {
			logf("scrcpy: control reader stopped: %v", err)
		}
	}
}

// Info returns the connected device name, codec, and current video dimensions.
func (s *Session) Info() Info {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	return s.info
}

// readAudioHeader performs the audio stream's four-byte codec header read that
// Start kicks off without waiting for. It publishes the outcome and closes
// audioDone so AudioWait/AudioInfo/AudioErr can observe it.
func (s *Session) readAudioHeader() {
	defer close(s.audioDone)

	var (
		info          AudioInfo
		ok            bool
		err           error
		releaseSocket bool
	)
	_ = s.audioConn.SetReadDeadline(time.Now().Add(audioHeaderTimeout))
	codec, readErr := readAudioHeader(s.audioReader)
	_ = s.audioConn.SetReadDeadline(time.Time{})
	switch {
	case readErr != nil:
		err = fmt.Errorf("scrcpy: audio header: %w", readErr)
		releaseSocket = true
	case codec == "":
		// The device could not capture audio (Android 10 and older). Video
		// continues; the session just has no sound.
		releaseSocket = true
	case codec != "raw":
		err = fmt.Errorf("scrcpy: audio header: unexpected audio codec %q (raw was requested)", codec)
		releaseSocket = true
	default:
		info = AudioInfo{Codec: codec, SampleRate: 48000, Channels: 2}
		ok = true
	}

	// No audio pump will ever consume an unusable socket; release it now.
	// Close ignores the resulting net.ErrClosed on its own close.
	if releaseSocket && s.audioConn != nil {
		_ = s.audioConn.Close()
	}

	s.audioMu.Lock()
	if s.closed.Load() {
		// Teardown raced the read: report closed, not a header failure.
		s.audioOK = false
		s.audioErr = nil
	} else {
		s.audioInfo = info
		s.audioOK = ok
		s.audioErr = err
	}
	s.audioMu.Unlock()
}

// AudioInfo reports the audio stream's format; ok is false when audio was not
// requested, the device could not capture it, or the asynchronous header read
// has not completed yet. Use AudioWait to block until the header resolved.
func (s *Session) AudioInfo() (AudioInfo, bool) {
	s.audioMu.RLock()
	defer s.audioMu.RUnlock()
	return s.audioInfo, s.audioOK
}

// AudioErr reports why the audio stream could not be used once the header read
// has finished; nil while pending, when audio is unavailable, or when it is
// ready.
func (s *Session) AudioErr() error {
	s.audioMu.RLock()
	defer s.audioMu.RUnlock()
	return s.audioErr
}

// AudioWait waits for the asynchronous audio codec header read to resolve. It
// returns (info, true, nil) once raw PCM audio is ready, (zero, false, nil)
// when audio was not requested or the device cannot capture it, and (zero,
// false, err) when the header was unusable or ctx ended first. After the
// session was closed it returns io.EOF.
func (s *Session) AudioWait(ctx context.Context) (AudioInfo, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	done := s.audioDone
	if done == nil {
		return AudioInfo{}, false, nil
	}
	select {
	case <-done:
	case <-ctx.Done():
		return AudioInfo{}, false, ctx.Err()
	}
	if s.closed.Load() {
		return AudioInfo{}, false, io.EOF
	}
	s.audioMu.RLock()
	defer s.audioMu.RUnlock()
	if s.audioErr != nil {
		return AudioInfo{}, false, s.audioErr
	}
	if !s.audioOK {
		return AudioInfo{}, false, nil
	}
	return s.audioInfo, true, nil
}

// watchRead arms cancellation of a blocking stream read. The first context a
// session reads with installs one session-wide context.AfterFunc that expires
// both the video and audio read deadlines when the context is done; later reads
// with the same context (the normal case: one run context shared by both
// pumps) reuse it instead of registering a watcher per packet. A read with a
// different context falls back to a per-call watcher, and a nil context or one
// without a Done channel needs none. The returned stop, when non-nil, must be
// called once the read returns.
func (s *Session) watchRead(ctx context.Context, conn net.Conn) (stop func() bool) {
	if ctx == nil || conn == nil {
		return nil
	}
	done := ctx.Done()
	if done == nil {
		return nil
	}

	s.watchMu.Lock()
	if s.closed.Load() {
		s.watchMu.Unlock()
		return nil
	}
	if s.watchDone == nil {
		s.watchDone = done
		s.watchStop = context.AfterFunc(ctx, func() {
			now := time.Now()
			if s.videoConn != nil {
				_ = s.videoConn.SetReadDeadline(now)
			}
			if s.audioConn != nil {
				_ = s.audioConn.SetReadDeadline(now)
			}
		})
		s.watchMu.Unlock()
		return nil
	}
	same := s.watchDone == done
	s.watchMu.Unlock()
	if same {
		return nil
	}
	return context.AfterFunc(ctx, func() {
		_ = conn.SetReadDeadline(time.Now())
	})
}

// ReadAudio returns the next audio packet. Raw mode packets are PCM s16le,
// 48 kHz stereo, length-aligned to whole samples. It returns io.EOF when the
// session has no audio or the stream ends. The packet's Data aliases a buffer
// owned by the session and is only valid until the next ReadAudio call.
func (s *Session) ReadAudio(ctx context.Context) (AudioPacket, error) {
	s.audioMu.RLock()
	ready, reader, conn := s.audioOK, s.audioReader, s.audioConn
	s.audioMu.RUnlock()
	if !ready || reader == nil || s.closed.Load() {
		return AudioPacket{}, io.EOF
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return AudioPacket{}, err
		}
	}

	stop := s.watchRead(ctx, conn)

	pkt, buf, err := readAudioPacketBuf(reader, s.audioBuf)
	s.audioBuf = buf
	if stop != nil {
		stop()
	}
	if err != nil {
		if s.closed.Load() || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
			return AudioPacket{}, io.EOF
		}
		if ctx != nil && ctx.Err() != nil {
			return AudioPacket{}, ctx.Err()
		}
		return AudioPacket{}, err
	}
	return pkt, nil
}

// Control returns the thread-safe control message writer for this session.
func (s *Session) Control() *Controller {
	return s.controller
}

// SetDisplayPower blanks or restores the device panel while the session keeps
// running: video keeps streaming and injected input keeps working with the
// panel off. The server restores the panel when the session ends, and Close
// asks for it explicitly as well. The write waits for earlier control
// messages to drain, then is bounded by panelWriteTimeout: the deadline is
// armed and cleared under the controller's write slot, so it bounds only this
// message — a slow input write ahead of it is neither timed out nor cut short
// by the toggle.
func (s *Session) SetDisplayPower(on bool) error {
	s.displayMu.Lock()
	defer s.displayMu.Unlock()

	if s.closed.Load() {
		return errors.New("scrcpy: session is closed")
	}
	if s.controller == nil {
		return errors.New("scrcpy: session has no control channel")
	}
	if err := s.controller.setDisplayPowerAfterSerial(on, panelWriteTimeout); err != nil {
		return err
	}
	s.displayOff.Store(!on)
	return nil
}

// DisplayOff reports whether the session has blanked the device panel.
func (s *Session) DisplayOff() bool {
	return s.displayOff.Load()
}

// abort ends the video stream after the control channel broke: with a torn
// control message the stream cannot be resynchronised, so the session ends
// like a dropped stream and ReadVideo reports why instead of a bare EOF.
func (s *Session) abort(err error) {
	s.abortMu.Lock()
	if s.abortErr == nil {
		s.abortErr = err
	}
	s.abortMu.Unlock()
	if s.videoConn != nil {
		_ = s.videoConn.Close()
	}
}

func (s *Session) abortCause() error {
	s.abortMu.Lock()
	defer s.abortMu.Unlock()
	return s.abortErr
}

// lockDisplay takes displayMu, giving up after timeout. Close uses it so a
// toggle stuck behind a wedged control write cannot hold teardown forever.
func (s *Session) lockDisplay(timeout time.Duration) bool {
	if s.displayMu.TryLock() {
		return true
	}
	deadline := time.Now().Add(timeout)
	for {
		if s.displayMu.TryLock() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// ReadVideo reads the next H.264 packet (config or frame) from the video stream.
// Mid-stream session metadata headers update Session.Info() transparently.
// Returns io.EOF when the stream ends or the session is closed. The packet's
// Data aliases a buffer owned by the session and is only valid until the next
// ReadVideo call.
func (s *Session) ReadVideo(ctx context.Context) (VideoPacket, error) {
	if s.closed.Load() {
		return VideoPacket{}, io.EOF
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return VideoPacket{}, err
		}
	}

	stop := s.watchRead(ctx, s.videoConn)

	pkt, buf, err := readVideoPacketBuf(s.videoReader, s.videoBuf, func(w, h int) {
		s.infoMu.Lock()
		s.info.Width = w
		s.info.Height = h
		s.infoMu.Unlock()
	})
	s.videoBuf = buf
	if stop != nil {
		stop()
	}
	if err != nil {
		if s.closed.Load() {
			return VideoPacket{}, io.EOF
		}
		// A broken control channel closes the video socket to end the
		// session; report the control failure rather than an EOF that looks
		// like the sender merely stopped streaming.
		if aerr := s.abortCause(); aerr != nil {
			return VideoPacket{}, aerr
		}
		if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
			return VideoPacket{}, io.EOF
		}
		if ctx != nil && ctx.Err() != nil {
			return VideoPacket{}, ctx.Err()
		}
		return VideoPacket{}, err
	}
	return pkt, nil
}

// Close closes the video and control sockets, removes the adb tunnel, and waits
// briefly for the server process to terminate. It is idempotent and safe to call
// concurrently with ReadVideo.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		// Stop new panel toggles at once. A toggle already past this check
		// finishes (or fails) under displayMu below, so Close still sees the
		// state it left behind.
		s.closed.Store(true)
		// Release the session-wide read-deadline watcher; closing the sockets
		// below unblocks any in-flight read.
		s.watchMu.Lock()
		if s.watchStop != nil {
			s.watchStop()
			s.watchStop = nil
		}
		s.watchDone = nil
		s.watchMu.Unlock()
		// A toggle racing teardown is serialised through displayMu. It can
		// hold that lock while waiting behind an input write on a wedged
		// socket, though, so wait one write budget and then close the control
		// socket to unblock it: a wedged socket must never hold Close (and
		// the receiver's Stop) hostage. The server's cleanup restores the
		// panel when the session dies, so an abandoned restore loses nothing.
		locked := s.lockDisplay(panelWriteTimeout)
		if !locked && s.controller != nil {
			s.controller.close()
			s.displayMu.Lock()
			locked = true
		}
		if locked {
			// Turn the panel back on before tearing the sockets down. The
			// server's cleanup process also restores it when the session
			// dies, but asking first keeps the screen on as soon as the user
			// disconnects. The write is bounded so a stalled socket cannot
			// block Close indefinitely.
			if s.displayOff.Swap(false) && s.controller != nil {
				_ = s.controller.setDisplayPowerWithin(true, panelWriteTimeout)
			}
			s.displayMu.Unlock()
		}
		if s.controller != nil {
			s.controller.close()
		}

		var errs []error
		if s.videoConn != nil {
			if err := s.videoConn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, err)
			}
		}
		if s.audioConn != nil {
			if err := s.audioConn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, err)
			}
		}
		if s.controlConn != nil {
			if err := s.controlConn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, err)
			}
		}
		if s.audioDone != nil {
			// Closing the audio socket unblocks a pending header read at once;
			// join the reader so it cannot outlive the session.
			select {
			case <-s.audioDone:
			case <-time.After(time.Second):
			}
		}

		if s.drainDone != nil {
			<-s.drainDone
		}

		if s.adbClient != nil && s.port > 0 && s.serial != "" {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := s.adbClient.ForwardRemove(rmCtx, s.serial, fmt.Sprintf("tcp:%d", s.port))
			rmCancel()
			if s.remoteSocket != "" {
				deactivateForward(s.serial, s.port, s.remoteSocket)
			}
			if err != nil && !isForwardNotFound(err) {
				// A missing forward is not fatal (already torn down); any other
				// failure keeps the registry record so a later Start can retry.
				errs = append(errs, err)
			} else if s.remoteSocket != "" {
				unregisterForward(s.serial, s.port, s.remoteSocket)
			}
		}

		if s.procDone != nil {
			select {
			case <-s.procDone:
			case <-time.After(750 * time.Millisecond):
				if s.procCancel != nil {
					s.procCancel()
				}
				select {
				case <-s.procDone:
				case <-time.After(500 * time.Millisecond):
				}
			}
		} else if s.procCancel != nil {
			s.procCancel()
		}

		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

func normalizeLogLevel(level string) (string, error) {
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "" {
		return "info", nil
	}
	switch level {
	case "verbose", "debug", "info", "warn", "error":
		return level, nil
	default:
		return "", fmt.Errorf("scrcpy: unsupported log level %q", level)
	}
}

func generateSCID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("scrcpy: generate scid: %w", err)
	}
	// 31-bit non-negative integer, matching scrcpy.c.
	scid := binary.BigEndian.Uint32(b[:]) & 0x7fffffff
	return fmt.Sprintf("%08x", scid), nil
}

func pushServerJar(ctx context.Context, client *adb.Client, serial string) error {
	if len(ServerJar) == 0 {
		return errors.New("embedded server jar is empty")
	}
	f, err := os.CreateTemp("", "scrcpy-server-*.jar")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	defer os.Remove(tmpPath)

	if _, err := f.Write(ServerJar); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return client.Push(ctx, serial, tmpPath, deviceServerPath)
}

func buildServerArgs(opt Options, scidHex, logLevel string) []string {
	args := []string{
		"-s", opt.Serial,
		"shell",
		"CLASSPATH=" + deviceServerPath,
		"app_process",
		"/",
		"com.genymobile.scrcpy.Server",
		ServerVersion,
		"scid=" + scidHex,
		"log_level=" + logLevel,
		"video=true",
		"video_codec=h264",
		"audio=" + strconv.FormatBool(opt.Audio),
		"control=true",
		"tunnel_forward=true",
		// Always explicit: the server defaults to no clipboard listener, and
		// an old default must not leak device clipboard text to the PC.
		"clipboard_autosync=" + strconv.FormatBool(opt.ClipboardSync),
	}
	if opt.KeepActive {
		// Signal user activity every few seconds so the phone does not fall
		// asleep from its screen timeout while the user operates it from the
		// PC — essential once the panel is blanked by "screen off" mode.
		args = append(args, "keep_active=true")
	}
	if opt.Audio {
		// Raw PCM keeps the receiver free of a second audio decoder: scrcpy
		// sends 48 kHz stereo s16le, the format waveOut already plays.
		args = append(args, "audio_codec=raw")
	}
	if opt.MaxSize > 0 {
		args = append(args, fmt.Sprintf("max_size=%d", opt.MaxSize))
	}
	if opt.MaxFPS > 0 {
		args = append(args, fmt.Sprintf("max_fps=%d", opt.MaxFPS))
	}
	if opt.BitRate > 0 {
		args = append(args, fmt.Sprintf("video_bit_rate=%d", opt.BitRate))
	}
	return args
}

// connectVideoWithRetry dials the forwarded video socket until the server
// accepts it. Retries back off exponentially from 10 ms and cap at 25 ms: the
// server usually starts listening within a few hundred milliseconds of
// app_process starting, so a longer cap only adds dead time before the first
// successful dial. The attempt budget keeps roughly the same total wait as
// before (about 10 s).
func connectVideoWithRetry(ctx context.Context, addr string, procDone <-chan struct{}, getProcErr func() error) (net.Conn, error) {
	const (
		maxAttempts = 400
		minDelay    = 10 * time.Millisecond
		maxDelay    = 25 * time.Millisecond
	)

	dialer := net.Dialer{Timeout: 2 * time.Second}
	var lastErr error
	delay := minDelay

	for attempt := 0; attempt < maxAttempts; attempt++ {
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return nil, fmt.Errorf("%w (last error: %v)", ctx.Err(), lastErr)
			}
			return nil, ctx.Err()
		case <-procDone:
			return nil, fmt.Errorf("server exited before accepting connection (%v)", getProcErr())
		default:
		}

		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			// Wait for the server's dummy byte (with a bounded read deadline so
			// we detect a dead adb forward socket or cancelled ctx promptly).
			deadline := time.Now().Add(2 * time.Second)
			if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
				deadline = ctxDeadline
			}
			_ = conn.SetReadDeadline(deadline)
			err = readDummyByte(conn)
			_ = conn.SetReadDeadline(time.Time{})
			if err == nil {
				return conn, nil
			}
			_ = conn.Close()
		}
		lastErr = err

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("%w (last error: %v)", ctx.Err(), lastErr)
		case <-procDone:
			timer.Stop()
			return nil, fmt.Errorf("server exited before accepting connection (%v)", getProcErr())
		case <-timer.C:
		}
		delay = min(delay*2, maxDelay)
	}

	return nil, fmt.Errorf("timed out waiting for server dummy byte: %w", lastErr)
}

func readHandshake(ctx context.Context, videoConn net.Conn) (Info, *bufio.Reader, error) {
	done := make(chan struct{})
	defer close(done)

	if ctx != nil && ctx.Done() != nil {
		if deadline, ok := ctx.Deadline(); ok {
			_ = videoConn.SetReadDeadline(deadline)
			defer func() { _ = videoConn.SetReadDeadline(time.Time{}) }()
		}
		go func() {
			select {
			case <-ctx.Done():
				_ = videoConn.SetReadDeadline(time.Now())
			case <-done:
			}
		}()
	}

	r := bufio.NewReaderSize(videoConn, 64*1024)

	name, err := readDeviceName(r)
	if err != nil {
		return Info{}, nil, err
	}
	codec, err := readCodecID(r)
	if err != nil {
		return Info{}, nil, err
	}
	w, h, err := readInitialSessionMeta(r)
	if err != nil {
		return Info{}, nil, err
	}

	return Info{
		DeviceName: name,
		Codec:      codec,
		Width:      w,
		Height:     h,
	}, r, nil
}

type logRing struct {
	mu    sync.Mutex
	max   int
	lines []string
}

func newLogRing(maxLines int) *logRing {
	return &logRing{max: maxLines}
}

func (r *logRing) Add(line string) {
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lines) >= r.max {
		copy(r.lines, r.lines[1:])
		r.lines[len(r.lines)-1] = line
		return
	}
	r.lines = append(r.lines, line)
}

func (r *logRing) Tail() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

const maxServerLogLineBytes = 16 << 10

type serverLogWriter struct {
	mu   sync.Mutex
	ring *logRing
	logf func(string, ...any)
	buf  string
}

func (w *serverLogWriter) emitLineLocked(line string) {
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return
	}
	w.ring.Add(line)
	if w.logf != nil {
		w.logf("scrcpy-server: %s", line)
	}
}

func (w *serverLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	total := len(p)
	for len(p) > 0 {
		idx := bytes.IndexByte(p, '\n')
		if idx >= 0 {
			chunk := p[:idx]
			room := maxServerLogLineBytes - len(w.buf)
			if room > 0 {
				if len(chunk) > room {
					chunk = chunk[:room]
				}
				w.buf += string(chunk)
			}
			w.emitLineLocked(w.buf)
			w.buf = ""
			p = p[idx+1:]
			continue
		}
		room := maxServerLogLineBytes - len(w.buf)
		if room <= 0 {
			w.emitLineLocked(w.buf)
			w.buf = ""
			continue
		}
		if len(p) > room {
			w.buf += string(p[:room])
			w.emitLineLocked(w.buf)
			w.buf = ""
			p = p[room:]
			continue
		}
		w.buf += string(p)
		break
	}
	return total, nil
}

func (w *serverLogWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.emitLineLocked(w.buf)
	w.buf = ""
}

// Ensure exec.Cmd is only referenced cleanly; unused import guard if needed.
var _ = (*exec.Cmd)(nil)
