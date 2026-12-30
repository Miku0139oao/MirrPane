// Package airplayd is the receiver process: it advertises this machine as an
// AirPlay receiver, answers the UI's control requests over stdio JSON-RPC,
// receives screen-mirroring streams and decodes them.
//
// Release builds ship one MirrPane.exe. The UI runs the receiver by
// re-executing that same executable with SelfExecArg, so the receiver code is
// an importable package instead of a second binary.
package airplayd

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/frames"
	"github.com/Miku0139oao/MirrPane/backend/internal/mdns"
	"github.com/Miku0139oao/MirrPane/backend/internal/mirror"
	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
	"github.com/Miku0139oao/MirrPane/backend/internal/pairing"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/rtsp"
	"github.com/Miku0139oao/MirrPane/backend/internal/trust"
)

// frameCount counts received access units, for the first-frames log line.
var frameCount atomic.Uint64

// audioFrames counts decoded audio access units.
var audioFrames atomic.Uint64

// receiverWiring binds the receiver's callbacks to the frame sink, the audio
// player and the screen recorder. Keeping the callbacks in one type lets the
// tests drive the real OnFrame / OnAudio / OnState wiring — the path that
// feeds the recorder — without booting a receiver.
type receiverWiring struct {
	sink        *frameSink
	speaker     *audioout.Player
	recorder    *screenRecorder
	live        *liveOutput
	obs         *obsfeed.Publisher
	state       *runtimeState
	android     *androidManager
	frameCount  *atomic.Uint64
	audioFrames *atomic.Uint64
	chatty      bool
	running     func() *receiver.Receiver
}

// events returns the callbacks handed to receiver.New.
func (w *receiverWiring) events() receiver.Events {
	return receiver.Events{
		OnVideoReset: w.sink.ResetStream,
		OnAudioReset: w.speaker.Flush,
		OnClient:     func(_, name, _ string) { w.state.setSender(name) },
		OnFrame: func(f *mirror.Frame) {
			n := w.frameCount.Add(1)
			w.sink.Handle(f)
			if !w.chatty {
				return
			}
			switch {
			case n <= 5:
				log.Printf("video: #%d ntp=%d dur=%d %s %d bytes %v",
					n, f.NTP, f.Duration, f.Codec, len(f.Data), f.Valid)
			case n%60 == 0:
				if r := w.running(); r != nil {
					b, fr := r.Stats()
					width, height := w.sink.Size()
					log.Printf("video: %d frames, %.1f MiB, %s, last %d KiB %v, decoded %dx%d (%d pictures)",
						fr, float64(b)/(1<<20), f.Codec, len(f.Data)/(1<<10), f.Valid, width, height, w.sink.Frames())
				}
			}
		},
		OnGeometry: func(s mirror.Size) {
			log.Printf("video: display %dx%d, source %dx%d, offset %d,%d",
				s.Width, s.Height, s.SourceWidth, s.SourceHeight, s.XOffset, s.YOffset)
		},
		OnAudio: func(f *decode.AudioFrame) {
			w.speaker.Write(f.Samples)
			w.recorder.WriteAudio(f.Samples, f.SampleRate, f.Channels)
			w.live.WriteAudio(f.Samples, f.SampleRate, f.Channels)
			w.obs.WriteAudio(f.Samples, f.SampleRate, f.Channels)
			n := w.audioFrames.Add(1)
			if !w.chatty {
				return
			}
			if n <= 5 || n%200 == 0 {
				log.Printf("audio: #%d %d frames, %d ch, %d Hz", n, f.Frames(), f.Channels, f.SampleRate)
			}
		},
		OnState: w.handleState,
	}
}

// handleState applies one AirPlay state transition: an incoming session ends
// any Android session, an AirPlay-owned recording ends with the AirPlay
// stream, and the runtime state follows.
func (w *receiverWiring) handleState(s receiver.Status, reason string) {
	// One source owns the display: a live AirPlay session ends any Android
	// session instead of letting two producers interleave. Only StatusLive
	// preempts: StatusConnecting is emitted for any unauthenticated /fp-setup
	// or pair-setup probe (including abandoned pairing attempts), which must
	// not kill an Android mirror and its recording.
	if s == receiver.StatusLive {
		w.android.Stop()
	}
	if s != receiver.StatusLive {
		// Only an AirPlay-owned recording ends here: AirPlay also reports idle
		// for unrelated control events (trust resets, pair-verify closes)
		// while an Android session is mirroring and recording.
		w.recorder.StopSource(recordSourceAirPlay, "AirPlay 鏡像已結束")
		w.live.SourceEnded(recordSourceAirPlay)
	} else {
		w.live.SetSource(recordSourceAirPlay, reason == "audio", true)
		w.recorder.SetSource(recordSourceAirPlay)
	}
	w.state.set(s, reason)
	log.Printf("state: %v (%s)", s, reason)
	if r := w.running(); s == receiver.StatusInterrupted && r != nil {
		// A silent session needs a verdict: were there packets at all?
		got, dropped, decoded := r.AudioStats()
		log.Printf("audio: stream ended with %d packet(s), %d dropped, %d decoded",
			got, dropped, decoded)
	}
}

// noteLog carries the startup facts — the bound ports and the advertised name.
// These are printed whether or not verbose logging is on, because they are the
// lines a bug report needs; -log sends them to a file as well.
var noteLog = log.New(os.Stderr, "", log.LstdFlags)

// note prints one startup fact to the console and, when a log file is in use,
// to the file too.
func note(format string, args ...any) {
	noteLog.Printf(format, args...)
}

// SelfExecArg is the first argument that turns MirrPane.exe into the receiver
// process. The UI passes it when it re-executes itself; Main strips it before
// parsing the receiver's own flags.
const SelfExecArg = "--airplayd"

// Main runs the receiver process until it is stopped by a signal or by the
// parent process exiting. It parses its own flags from os.Args.
func Main() {
	var (
		name     = flag.String("name", "鏡屏", "receiver name shown on iPhone/iPad")
		dataDir  = flag.String("data", "", "folder for settings and keys (default: config beside the executable)")
		port     = flag.Int("port", 0, "control port (0 prefers 7000, else any free)")
		livePort = flag.Int("live-port", defaultLivePort, "localhost port for the OBS live stream (0 picks a free one)")
		width    = flag.Int("width", 0, "virtual display width (0 uses config.json)")
		height   = flag.Int("height", 0, "virtual display height (0 uses config.json)")
		maxFPS   = flag.Int("fps", 0, "max frames per second announced to the sender (0 uses config.json)")
		record   = flag.String("record", "", "save the mirrored H.264 stream to this folder for offline replay")
		shmName  = flag.String("shm", `Local\MirrPaneFrames`, "shared-memory section the UI reads frames from")
		logFile  = flag.String("log", "", "also write the log to this file (implies -v)")
		parent   = flag.Int("parent-pid", 0, "exit when this process exits (set by the UI)")
		verbose  = flag.Bool("v", false, "verbose logging")
		// Read-only diagnostics: run before the receiver lock, log truncation,
		// runtime setup and any network listener, then exit.
		selfCheck     = flag.Bool("self-check", false, "run read-only environment checks, print a report, and exit")
		selfCheckJSON = flag.Bool("json", false, "with -self-check, print the report as JSON")
		selfCheckLog  = flag.Bool("self-check-log", false, "with -self-check, also write logs/self-check.txt beside the executable")
	)
	flag.Parse()

	if *selfCheck {
		os.Exit(runSelfCheckCLI(os.Stdout, os.Stderr, SelfCheckOptions{}, *selfCheckJSON, *selfCheckLog))
	}

	// The UI controls the receiver over the child's stdin/stdout pipes with
	// newline-delimited JSON RPC (internal/airplayrpc). The server starts
	// before any startup message so every stdout line — ffmpeg_setup progress,
	// the ready event and method responses — shares one writer. The control
	// surface is published once the receiver components exist; requests that
	// arrive earlier are answered as unavailable, and the UI waits for ready.
	var control atomic.Pointer[controlAPI]
	rpc := airplayrpc.NewServer(os.Stdin, os.Stdout, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		api := control.Load()
		if api == nil {
			return nil, airplayrpc.Unavailable("接收器仍在啟動")
		}
		return api.Handle(ctx, method, params)
	})
	rpcCtx, cancelRPC := context.WithCancel(context.Background())
	defer cancelRPC()
	rpcDone := make(chan struct{})
	go func() {
		defer close(rpcDone)
		_ = rpc.Serve(rpcCtx)
	}()

	parentGone, err := watchParent(*parent)
	if err != nil {
		startup(rpc, err.Error(), true, true)
		os.Exit(1)
	}
	dataFolder := *dataDir
	if dataFolder == "" {
		dataFolder = defaultDataDir()
	}
	owner, err := config.LockReceiver(dataFolder)
	if err != nil {
		startup(rpc, err.Error(), true, true)
		os.Exit(1)
	}
	defer owner.Close()

	// The shipped build has no console (see package.ps1), so a log file is the only
	// evidence a run leaves behind: it is on by default and -log overrides where
	// it goes. Naming it on the command line also turns on the chatty lines.
	chatty := *verbose || *logFile != ""
	logPath := *logFile
	if logPath == "" {
		logPath = defaultLogPath()
	}
	if logPath != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err == nil {
			if f, err := openReceiverLog(logPath, 4<<20); err == nil {
				defer f.Close()
				// A piped stderr with no reader would eventually block every
				// write, and the logger's mutex would freeze the whole process.
				var w io.Writer = f
				if hasConsole() {
					w = io.MultiWriter(f, tolerantWriter{os.Stderr})
				}
				log.SetOutput(w)
				log.SetFlags(log.LstdFlags | log.Lmicroseconds)
				noteLog.SetOutput(w)
			}
		}
	}
	if !chatty && logPath == "" {
		log.SetOutput(devNull{})
	}

	cfg, err := config.Load(dataFolder, *name)
	if err != nil {
		fatalStartup(rpc, err.Error())
	}
	ip := protocol.LocalIPv4()
	// A pinned broadcast interface replaces the automatically selected LAN
	// address in the startup facts and the SRT URL. mDNS resolves the same
	// selector independently (and reports a failure in its Status).
	if cfg.BroadcastInterface != "" {
		if pinnedIP, pinErr := protocol.LocalIPv4For(cfg.BroadcastInterface); pinErr != nil {
			note("broadcast interface: %v", pinErr)
		} else {
			ip = pinnedIP
		}
	}
	seed, err := cfg.Seed()
	if err != nil {
		fatalStartup(rpc, err.Error())
	}
	keys, err := pairing.KeysFromSeed(seed)
	if err != nil {
		fatalStartup(rpc, err.Error())
	}
	trusted, err := trust.Open(dataFolder, keys.PublicKey())
	if err != nil {
		fatalStartup(rpc, err.Error())
	}

	info := protocol.NewDeviceInfo(cfg.Name, cfg.DeviceID)
	info.PairingID = cfg.PairingID
	info.PublicKey = keys.PublicKeyHex()

	// Optional capture for offline replay; only active with -record. The sink
	// closes it, together with the decoder and the frame section.
	var rec *streamRecorder
	if *record != "" {
		rec, err = newStreamRecorder(*record)
		if err != nil {
			fatalStartup(rpc, err.Error())
		}
	}

	// Effective display & runtime settings come from config.json unless
	// explicitly overridden on the command line.
	display := effectiveDisplay(cfg, *width, *height, *maxFPS)

	// The frame section is created before the UI starts so the UI can attach to
	// a name that already exists.
	pub, err := frames.NewPublisher(*shmName, display.Width, display.Height)
	if err != nil {
		fatalStartup(rpc, err.Error())
	}

	// The MirrPane OBS plugin reads pictures and audio from a fixed-name
	// section. A failure (for example a second receiver already owning the
	// name) only disables the plugin path; the UI and the live stream still
	// work, and the virtual camera deliberately does not claim its dedicated
	// section either (see below).
	obsPub, obsErr := obsfeed.NewPublisher(obsfeed.DefaultName)
	if obsErr != nil {
		note("obs plugin: %v", obsErr)
	} else {
		defer obsPub.Close()
	}

	// The DirectShow virtual camera reads its pictures from a dedicated
	// section (`Local\MirrPaneVCam`) so OBS keeps its GPU zero-copy path while
	// the camera is attached. It is created only once this receiver owns the
	// OBS section: a receiver refused the OBS section (another one is live,
	// possibly an older build that only speaks the legacy camera words) must
	// not take the camera section away from it or stamp camera words there.
	// A failure only leaves filters on the legacy OBS-section path.
	var vcamPub *obsfeed.Publisher
	if obsErr == nil {
		vcamPub, err = obsfeed.NewVCamPublisher(obsfeed.VCamName)
		if err != nil {
			vcamPub = nil
			note("virtual camera section: %v", err)
		} else {
			defer vcamPub.Close()
		}
	}

	// The port is advertised over mDNS, so clients follow whatever we bind. Port
	// 7000 is the AirPlay convention; any free port works when it is taken.
	controlPort, err := listenControl(*port)
	if err != nil {
		fatalStartup(rpc, err.Error())
	}
	defer controlPort.Close()
	port = &controlPort.port

	srv := rtsp.New(info, display)

	// The UI reads setup progress from stdout before the control surface is ready.
	startup(rpc, "正在偵測 FFmpeg…", false, false)
	executable, err := os.Executable()
	if err != nil {
		startup(rpc, err.Error(), true, true)
		os.Exit(1)
	}
	// The downloader enforces a 30s idle timeout per read and retries resumable
	// ranges, so the outer cap only bounds the whole provisioning step. A parent
	// exit cancels provisioning too, so a dying UI cannot leave a receiver
	// downloading FFmpeg for half an hour.
	setupContext, cancelSetup := context.WithTimeout(context.Background(), 30*time.Minute)
	if parentGone != nil || *parent > 0 {
		var controlCancel <-chan struct{}
		if *parent > 0 {
			controlCancel = rpcDone
		}
		go func() {
			select {
			case <-parentGone:
				cancelSetup()
			case <-controlCancel:
				cancelSetup()
			case <-setupContext.Done():
			}
		}()
	}
	runtimeDir, setupErr := decode.PrepareRuntime(setupContext, filepath.Join(filepath.Dir(executable), "ffmpeg"), func(message string) {
		startup(rpc, message, false, false)
	})
	cancelSetup()
	if setupErr != nil {
		select {
		case <-parentGone:
			return
		default:
		}
		if *parent > 0 {
			select {
			case <-rpcDone:
				return
			default:
			}
		}
		startup(rpc, "FFmpeg 初始化失敗："+setupErr.Error(), true, true)
		os.Exit(1)
	}
	note("ffmpeg: runtime %s", runtimeDir)
	startup(rpc, "正在初始化解碼引擎與 AirPlay 廣播…", true, false)

	// The decoder opens in the background: creating the D3D11 device takes
	// about a third of a second in a fresh process, and the control surface and
	// mDNS advertising do not need it. The first access unit waits for it in
	// frameSink.Handle; a failed open is reported once the receiver is ready.
	recorder := newScreenRecorder(log.Default(), filepath.Join(filepath.Dir(dataFolder), "recordings"))
	// Instant replay is on by default in the shipped receiver; the ring only
	// buffers while a live session exists, and the AirPlay re-encode path uses
	// the hardware encoder only while an AirPlay session is live.
	recorder.SetReplayEnabled(true)
	defer recorder.Close()
	live := newLiveOutput(log.Default())
	live.SetMaxSubs(maxSRTClientLimit + 8)
	defer live.Close()
	sink := newLazyFrameSink(func() (*decode.Decoder, error) {
		return decode.NewDecoderWithOptions(decode.Options{
			PreferHardware: cfg.DecoderMode != "software",
			ColorRange:     cfg.ColorRange,
			ScaleFilter:    cfg.ScaleFilter,
		})
	}, pub, rec, recorder, live, obsPub, vcamPub)
	go func() {
		if err := sink.WaitDecoder(); err != nil {
			startup(rpc, "FFmpeg 載入失敗："+err.Error(), true, true)
			note("error: %v", err)
			os.Exit(1)
		}
		note("decode: FFmpeg %s", decode.Version())
	}()
	state := newRuntimeState()

	speaker := audioout.NewReceiverPlayer(cfg.AudioBuffer)
	speaker.SetDevice(cfg.AudioDevice)
	defer speaker.Close()

	android := newAndroidManager(log.Default(), sink, state, speaker, recorder, live, obsPub)
	defer android.Stop()
	live.requestKeyframe = android.RequestKeyframe
	// Android has no periodic-keyframe control on its own terms: the replay
	// ring asks scrcpy for a fresh keyframe when its newest anchor ages out.
	recorder.SetReplayKeyframeRequester(android.RequestKeyframe)

	var running atomic.Pointer[receiver.Receiver]
	wiring := &receiverWiring{
		sink:        sink,
		speaker:     speaker,
		recorder:    recorder,
		live:        live,
		obs:         obsPub,
		state:       state,
		android:     android,
		frameCount:  &frameCount,
		audioFrames: &audioFrames,
		chatty:      chatty,
		running:     running.Load,
	}
	recv, err := receiver.New(info, keys, trusted, log.Default(), wiring.events(), cfg.RequireApproval)
	if err != nil {
		fatalStartup(rpc, err.Error())
	}
	// Deferred last-first: the receiver stops the producers, then the sink waits
	// for any frame still in flight before freeing what it touches.
	running.Store(recv)
	defer sink.Close()
	defer recv.Close()

	srv.OnFPSetup = recv.FPSetup
	srv.OnPairSetup = recv.PairSetup
	srv.OnPairVerify = recv.PairVerify
	srv.OnSetup = recv.Setup
	srv.OnTeardown = recv.Teardown
	srv.OnSetParameter = recv.SetParameter
	srv.OnDisconnect = recv.DropSession
	srv.OnStop = recv.DropAllSessions

	adv := mdns.NewWithInterface(cfg.Name, *port, info, cfg.BroadcastInterface)
	srv.TXTRecord = adv.TXTRecord
	if err := srv.Serve(controlPort.ln); err != nil {
		fatalStartup(rpc, err.Error())
	}
	defer srv.Close()
	note("control: %s", srv.Addr())

	// The control surface lives on stdin/stdout, so it is ready before mDNS
	// advertising: registering the DNS-SD services takes a few hundred
	// milliseconds and the UI must not wait for it to show the waiting screen.
	shotsDir := filepath.Join(filepath.Dir(dataFolder), "screenshots")
	// The SRT output pulls the live stream from the loopback FLV listener, so
	// it reads live.URL() lazily: the URL is set once that listener is up.
	srtOut := newSRTOutput(log.Default(), live.URL)
	defer srtOut.Close()
	// The quit control method signals this channel; Main then runs the same
	// shutdown path as a stop signal (mDNS goodbye, recording finalized,
	// receiver and sink closed) and exits 0.
	quit := make(chan struct{}, 1)
	control.Store(newControlAPI(info, controlPort.port, cfg, state, sink, recv, speaker, shotsDir, android, recorder, live, srtOut, quit, withConfigDir(dataFolder), withMDNSStatus(adv.Status)))
	// Machine-readable handshake for the UI: the control methods are published
	// and the UI may start sending requests.
	if err := rpc.Emit("ready", nil); err != nil {
		log.Printf("control: ready: %v", err)
	}
	note("control: stdio")

	// The advertised name is the stored one, not the flag default: -name only
	// seeds config.json on first run. Advertising the flag meant a renamed
	// receiver kept announcing its old name, and a sender kept matching the
	// device it had already paired with.
	//
	// Start keeps the watchdog armed even when the first registration fails
	// (for example when no usable LAN interface exists yet), so an offline
	// start is not fatal: the receiver keeps serving the UI and advertises as
	// soon as the network comes up.
	if err := adv.Start(); err != nil {
		note("mdns: %v", err)
	}
	defer adv.Stop()
	if adv.String() == "not advertising" {
		note("advertising: waiting for a usable LAN interface (%s)", info.Name)
	} else {
		note("advertising: %s", info.Name)
	}
	if ip == "" {
		note("ip: (no usable LAN interface yet)")
	} else {
		note("ip: %s", ip)
	}

	// The native-quality live stream for OBS: a dedicated loopback listener
	// with a stable preferred port, announced in state so the UI can
	// show the URL. A taken preferred port falls back to any free one.
	if liveLn, liveErr := listenLive(*livePort); liveErr != nil {
		log.Printf("live: %v", liveErr)
	} else {
		liveURL := "http://" + liveLn.Addr().String() + "/live.flv"
		live.SetURL(liveURL)
		liveSrv := &http.Server{Handler: liveLoopbackOnly(live), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := liveSrv.Serve(liveLn); err != nil && err != http.ErrServerClosed {
				log.Printf("live: %v", err)
			}
		}()
		defer liveSrv.Close()
		note("live: %s", liveURL)
	}

	// The SRT output stays off until enabled in settings; a saved port starts
	// it with the receiver.
	if cfg.SRTPort > 0 {
		if srtPort, err := srtOut.Start(cfg.SRTPort); err != nil {
			log.Printf("srt: %v", err)
		} else {
			note("srt: srt://%s", net.JoinHostPort(ip, strconv.Itoa(srtPort)))
		}
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	// A supervised receiver also stops when the UI closes its end of the
	// stdin pipe (the control channel): the parent died or closed it, so the
	// same graceful shutdown runs (mDNS goodbye, recording finalized).
	var controlGone <-chan struct{}
	if *parent > 0 {
		controlGone = rpcDone
	}
	select {
	case <-stop:
	case <-quit:
	case <-parentGone:
	case <-controlGone:
	}
	// Cancel and briefly drain in-flight RPC handlers before deferred closes
	// tear down the subsystems they call into.
	cancelRPC()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	_ = rpc.Wait(waitCtx)
	cancelWait()
	note("stopped")
}

// fatalStartup reports a fatal startup error to the log and to the UI, then
// exits. Going through startup() lets the UI show the cause instead of a bare
// exit code (the cause used to sit only in the log file).
func fatalStartup(rpc *airplayrpc.Server, message string) {
	note("error: %s", message)
	startup(rpc, message, true, true)
	os.Exit(1)
}

// startup reports one provisioning progress or failure step to the UI as an
// ffmpeg_setup event on the stdio control channel.
func startup(rpc *airplayrpc.Server, message string, done, failed bool) {
	note("startup: %s", message)
	if rpc == nil {
		return
	}
	_ = rpc.Emit("ffmpeg_setup", struct {
		Message string `json:"message"`
		Done    bool   `json:"done"`
		Failed  bool   `json:"failed"`
	}{message, done, failed})
}

// Overrides apply to this process only. The control state and advertisement share the
// same effective values while config.json keeps the user's saved settings.
func effectiveDisplay(cfg *config.Config, width, height, fps int) rtsp.Display {
	if width > 0 {
		cfg.Width = width
	}
	if height > 0 {
		cfg.Height = height
	}
	if fps > 0 {
		cfg.MaxFPS = fps
	}
	return rtsp.Display{Width: cfg.Width, Height: cfg.Height, MaxFPS: cfg.MaxFPS, RefreshHz: float64(cfg.MaxFPS)}
}

// boundControl is the control listener together with the port it took.
type boundControl struct {
	ln   net.Listener
	port int
}

func (b *boundControl) Close() error { return b.ln.Close() }

// listenControl binds the control port. A requested port is honoured strictly;
// when none is requested it tries the AirPlay default before falling back to an
// ephemeral one, so two receivers on one machine can still coexist.
//
// The host part is empty on purpose: that makes the socket dual-stack, and an
// iPhone on an IPv6-capable network reaches this port over either family. Every
// other port the receiver reports follows the same rule.
func listenControl(requested int) (*boundControl, error) {
	candidates := []int{requested}
	if requested == 0 {
		candidates = []int{7000, 0}
	}
	var lastErr error
	for _, p := range candidates {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err != nil {
			lastErr = err
			continue
		}
		return &boundControl{ln: ln, port: ln.Addr().(*net.TCPAddr).Port}, nil
	}
	return nil, fmt.Errorf("no control port available: %w", lastErr)
}

type devNull struct{}

func (devNull) Write(p []byte) (int, error) { return len(p), nil }

// tolerantWriter drops write errors. A GUI-subsystem build has no console, so
// os.Stderr refuses writes; io.MultiWriter stops at the first failing writer, and
// without this the log file would lose every line that also went to stderr.
type tolerantWriter struct{ w io.Writer }

func (t tolerantWriter) Write(p []byte) (int, error) {
	n, _ := t.w.Write(p)
	return n, nil
}

// defaultDataDir keeps every file the receiver writes next to the executable,
// so the product can be moved by copying its folder.
func defaultDataDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "config"
	}
	return filepath.Join(filepath.Dir(exe), "config")
}

// defaultLogPath is logs/airplayd.log beside the executable, matching the layout
// in the plan. An empty result means there is nowhere sensible to write, in
// which case the caller leaves logging on the console.
func defaultLogPath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "logs", "airplayd.log")
}
