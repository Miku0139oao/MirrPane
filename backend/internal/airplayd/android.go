package airplayd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/mirror"
	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
	"github.com/Miku0139oao/MirrPane/backend/internal/scrcpy"
)

// Android session phases, as the UI polls them.
const (
	androidIdle       = "idle"
	androidConnecting = "connecting"
	androidLive       = "live"
	androidError      = "error"
)

// Android key codes from android.view.KeyEvent.
const (
	keycodeHome      = 3
	keycodeBack      = 4
	keycodeAppSwitch = 187
)

// androidManager owns the optional scrcpy session. It publishes the device's
// H.264 access units into the same frameSink the AirPlay mirror stream uses,
// so the rest of the pipeline — decoder, shared memory, HUD — is untouched.
type androidManager struct {
	log     *log.Logger
	sink    *frameSink
	state   *runtimeState
	speaker *audioout.Player
	rec     *screenRecorder
	live    *liveOutput
	obs     *obsfeed.Publisher

	mu     sync.Mutex
	client *adb.Client
	sess   *scrcpy.Session
	cancel context.CancelFunc
	// runDone is closed when the session goroutine started by Connect returns,
	// after its audio and clipboard pumps have been joined. Stop waits on it.
	runDone chan struct{}
	gen     uint64

	phase  string
	reason string
	errMsg string
	serial string
	model  string
	device string
	width  int
	height int
	// audio reports whether this session captures and plays device audio.
	audio bool
	// displayOff reports that the phone panel is blanked while the session
	// stays live ("熄屏操控").
	displayOff bool
	// push state of a file push in flight (POST /api/android/push): one push
	// runs at a time, and the progress is cleared when it returns.
	pushing     bool
	pushTotal   int
	pushDone    int
	pushCurrent string
}

// apiAndroid is the Android half of /api/state.
type apiAndroid struct {
	Phase  string `json:"phase"`
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
	Serial string `json:"serial,omitempty"`
	Model  string `json:"model,omitempty"`
	Device string `json:"device,omitempty"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	// Audio reports whether the device's audio is being captured and played.
	// Android 10 and older cannot capture playback audio; the picture then
	// mirrors without sound.
	Audio bool `json:"audio"`
	// DisplayOff reports that the phone panel is off while mirroring and
	// input injection continue.
	DisplayOff bool `json:"displayOff"`
	// Push progress while files are being copied to the device: how many
	// files the push will send, how many are done, and what is being sent
	// now (a file name, or "N 個檔案" while a batch push runs). All three are
	// cleared when the push finishes.
	PushTotal   int    `json:"pushTotal,omitempty"`
	PushDone    int    `json:"pushDone,omitempty"`
	PushCurrent string `json:"pushCurrent,omitempty"`
}

func newAndroidManager(logger *log.Logger, sink *frameSink, state *runtimeState, speaker *audioout.Player, rec *screenRecorder, live *liveOutput, obs *obsfeed.Publisher) *androidManager {
	if logger == nil {
		logger = log.Default()
	}
	return &androidManager{log: logger, sink: sink, state: state, speaker: speaker, rec: rec, live: live, obs: obs, phase: androidIdle}
}

func (m *androidManager) androidClient() (*adb.Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client != nil {
		return m.client, nil
	}
	path, err := adb.Find()
	if err != nil {
		return nil, err
	}
	client, err := adb.New(path)
	if err != nil {
		return nil, err
	}
	m.client = client
	return client, nil
}

// Devices lists what adb sees. A missing adb is reported as an error the UI
// turns into installation guidance, not silence.
func (m *androidManager) Devices(ctx context.Context) ([]adb.Device, error) {
	client, err := m.androidClient()
	if err != nil {
		return nil, err
	}
	return client.Devices(ctx)
}

// WirelessConnects an already-paired device over TCP.
func (m *androidManager) Wireless(ctx context.Context, address string) error {
	if err := validAndroidAddress(address); err != nil {
		return err
	}
	client, err := m.androidClient()
	if err != nil {
		return err
	}
	return client.Connect(ctx, address)
}

// MdnsServices lists the wireless-debugging endpoints adb discovered over
// mDNS; the UI uses them to find the connect port after pairing.
func (m *androidManager) MdnsServices(ctx context.Context) ([]adb.MdnsService, error) {
	client, err := m.androidClient()
	if err != nil {
		return nil, err
	}
	return client.MdnsServices(ctx)
}

// Pair performs adb wireless-debugging pairing with a code from the device
// and returns the pairing guid (the mDNS instance name) when adb reports it.
func (m *androidManager) Pair(ctx context.Context, address, code string) (string, error) {
	if err := validAndroidAddress(address); err != nil {
		return "", err
	}
	if !regexp.MustCompile(`^[0-9]{6}$`).MatchString(code) {
		return "", errors.New("配對碼必須是 6 位數字")
	}
	client, err := m.androidClient()
	if err != nil {
		return "", err
	}
	return client.Pair(ctx, address, code)
}

// Connect starts a session and returns immediately; the UI follows the phase
// through /api/state. Devices reach Connect only after a successful list.
func (m *androidManager) Connect(serial string, opt scrcpy.Options) error {
	if err := validAndroidSerial(serial); err != nil {
		return err
	}
	if status, _, _, _ := m.state.snapshot(); status != 0 {
		return errors.New("AirPlay 連線進行中，請先中斷再連接 Android 裝置")
	}
	m.Stop()

	m.mu.Lock()
	m.gen++
	gen := m.gen
	m.phase = androidConnecting
	m.reason = "正在啟動 Android 連線…"
	m.errMsg = ""
	m.serial = serial
	m.device = ""
	m.model = ""
	m.width, m.height = 0, 0
	m.audio = false
	m.displayOff = false
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	done := make(chan struct{})
	m.runDone = done
	m.mu.Unlock()

	go func() {
		defer close(done)
		m.run(ctx, gen, serial, opt)
	}()
	return nil
}

func (m *androidManager) run(ctx context.Context, gen uint64, serial string, opt scrcpy.Options) {
	client, err := m.androidClient()
	if err != nil {
		m.fail(gen, err)
		return
	}
	opt.Serial = serial
	// Clipboard sync: device→PC texts arrive through the scrcpy control
	// reader; PC→device texts are polled and sent once the session exists.
	var clip *clipboardBridge
	if opt.ClipboardSync {
		clip = newClipboardBridge(true, m.log.Printf)
		opt.OnClipboard = clip.DeviceText
	}
	startCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	sess, err := scrcpy.Start(startCtx, client, opt)
	cancel()
	if err != nil {
		m.fail(gen, screenstartError(err))
		return
	}

	info := sess.Info()
	m.mu.Lock()
	if m.gen != gen {
		m.mu.Unlock()
		_ = sess.Close()
		return
	}
	m.sess = sess
	m.phase = androidLive
	m.reason = ""
	m.errMsg = ""
	m.device = info.DeviceName
	m.width, m.height = info.Width, info.Height
	_, audioOK := sess.AudioInfo()
	m.audio = audioOK
	m.mu.Unlock()
	m.log.Printf("android: session live (%s, %s %dx%d)", serial, info.Codec, info.Width, info.Height)

	if info, ok := sess.AudioInfo(); ok {
		m.log.Printf("android: audio %s %d Hz %d ch", info.Codec, info.SampleRate, info.Channels)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	// pumpWG joins the audio and clipboard pumps: both read from the session,
	// which is closed before the wait below, so they exit promptly.
	var pumpWG sync.WaitGroup
	if audioOK && m.speaker != nil {
		pumpWG.Add(1)
		go func() {
			defer pumpWG.Done()
			m.pumpAudio(runCtx, sess)
		}()
	}
	if clip != nil {
		clip.setSend(func(text string) error {
			ctrl := sess.Control()
			if ctrl == nil {
				return errors.New("Android 控制通道未建立")
			}
			return ctrl.SetClipboard(text, false)
		})
		clip.Start()
		pumpWG.Add(1)
		go func() {
			defer pumpWG.Done()
			m.pumpClipboard(runCtx, clip)
		}()
	}

	m.sink.ResetStream()
	// Claim the live stream only if this session still owns the display: Stop
	// (for example an AirPlay session taking over) may have run since the
	// generation check above, and its SourceEnded must not be undone here.
	m.mu.Lock()
	if m.gen == gen && m.phase == androidLive && m.live != nil {
		m.live.SetSource(recordSourceAndroid, false, audioOK)
		if m.rec != nil {
			m.rec.SetSource(recordSourceAndroid)
		}
	}
	m.mu.Unlock()
	var streamErr error
	for {
		pkt, err := sess.ReadVideo(runCtx)
		if err != nil {
			if runCtx.Err() == nil {
				streamErr = fmt.Errorf("Android 串流結束：%w", err)
			}
			break
		}
		if pkt.Config && len(pkt.Data) == 0 {
			continue
		}
		m.mu.Lock()
		if m.gen != gen {
			m.mu.Unlock()
			break
		}
		if info := sess.Info(); info.Width > 0 && info.Height > 0 {
			m.width, m.height = info.Width, info.Height
		}
		m.mu.Unlock()
		m.sink.Handle(&mirror.Frame{
			Data:    pkt.Data,
			NTP:     pkt.PTS,
			Valid:   true,
			Codec:   mirror.CodecH264,
			Session: gen,
		})
	}
	cancelRun()
	// Close the session on every exit, not only through Stop: it restores a
	// blanked panel and removes the adb forward, and Stop's own Close is
	// idempotent. Closing before finish means the manager never reports the
	// panel on (displayOff reset) before the restore has been attempted.
	_ = sess.Close()
	// Wait for the pumps before anything downstream is flushed or closed:
	// pumpAudio writes to the speaker, recorder, live output and the OBS
	// shared-memory ring.
	pumpWG.Wait()
	if m.speaker != nil {
		m.speaker.Flush()
	}
	if streamErr != nil {
		m.fail(gen, streamErr)
	}
	m.finish(gen, streamErr != nil)
	if streamErr != nil && m.rec != nil {
		// The source went away on its own: finish the file it was feeding.
		m.rec.StopSource(recordSourceAndroid, "Android 串流已結束")
	}
}

// androidAudioReader is the part of a scrcpy session pumpAudio needs; tests
// feed it packets without an adb device.
type androidAudioReader interface {
	ReadAudio(ctx context.Context) (scrcpy.AudioPacket, error)
}

// pumpAudio plays scrcpy's raw PCM (48 kHz stereo s16le) through the same
// waveOut player the AirPlay path uses, so mute/volume/anti-jitter apply.
// The recorder taps the same samples ahead of that processing.
func (m *androidManager) pumpAudio(ctx context.Context, sess androidAudioReader) {
	// The conversion buffer is reused across packets: every consumer below
	// copies the samples before returning.
	var pcm []int16
	for {
		pkt, err := sess.ReadAudio(ctx)
		if err != nil {
			return
		}
		if pkt.Config || len(pkt.Data) < 4 {
			continue
		}
		n := len(pkt.Data) / 2
		if cap(pcm) < n {
			pcm = make([]int16, n)
		}
		samples := pcm16leInto(pcm[:n], pkt.Data)
		if m.speaker != nil {
			m.speaker.Write(samples)
		}
		if m.rec != nil {
			m.rec.WriteAudio(samples, 48000, 2)
		}
		if m.live != nil {
			m.live.WriteAudio(samples, 48000, 2)
		}
		if m.obs != nil {
			m.obs.WriteAudio(samples, 48000, 2)
		}
	}
}

// pumpClipboard checks the PC clipboard for new text until the session ends.
func (m *androidManager) pumpClipboard(ctx context.Context, clip *clipboardBridge) {
	t := time.NewTicker(clipboardPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			clip.PollPC()
		}
	}
}

// androidPushResult reports what a drag-and-drop transfer sent to the device.
type androidPushResult struct {
	Pushed []string             `json:"pushed"`
	Failed []androidPushFailure `json:"failed"`
}

type androidPushFailure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// androidDownloadDir is where dropped files land: the phone's user-visible
// Download folder, where the Files app and media scanner pick them up.
const androidDownloadDir = "/sdcard/Download/"

const (
	// maxAndroidPushFiles caps one drop: the files travel in one batched adb
	// push (falling back to one push per file) and the UI waits for the answer
	// before reporting the result.
	maxAndroidPushFiles = 32
	// maxAndroidPushBody leaves room for a full batch of long Windows paths.
	maxAndroidPushBody = 64 << 10
	// androidPushTimeout bounds a whole batch (large files over USB or Wi-Fi).
	androidPushTimeout = 10 * time.Minute
)

// adbPushFile copies one file to the device; a variable so tests can record
// and fail pushes without a real adb executable.
var adbPushFile = func(ctx context.Context, client *adb.Client, serial, local, remote string) error {
	return client.Push(ctx, serial, local, remote)
}

// adbPushMany copies several files into remoteDir in one adb invocation; a
// variable so tests can record and fail the batch without a real adb.
var adbPushMany = func(ctx context.Context, client *adb.Client, serial string, locals []string, remoteDir string) error {
	return client.PushMany(ctx, serial, locals, remoteDir)
}

// PushFiles copies local files into the device's Download folder and asks the
// media scanner to index them, so they show up in the gallery and file apps.
// Several valid files travel in one batched adb push; if the batch fails as a
// whole, the files are retried one by one so failures stay attributed per
// file. Every file is attempted; per-file failures are reported in Failed. An
// error is returned only when another push is already running, there is no
// live session, or adb is unavailable. While a push runs, its progress is
// reported in /api/state (apiAndroid.PushTotal/PushDone/PushCurrent).
func (m *androidManager) PushFiles(ctx context.Context, paths []string) (androidPushResult, error) {
	res := androidPushResult{Pushed: []string{}, Failed: []androidPushFailure{}}
	m.mu.Lock()
	if m.pushing {
		m.mu.Unlock()
		return res, errors.New("正在傳送檔案，請稍候")
	}
	sess := m.sess
	live := m.phase == androidLive
	serial := m.serial
	if sess == nil || !live {
		m.mu.Unlock()
		return res, errors.New("沒有進行中的 Android 工作階段")
	}
	m.pushing = true
	m.pushTotal, m.pushDone, m.pushCurrent = 0, 0, ""
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.pushing = false
		m.pushTotal, m.pushDone, m.pushCurrent = 0, 0, ""
		m.mu.Unlock()
	}()

	client, err := m.androidClient()
	if err != nil {
		return res, err
	}

	// Validate every path first so the valid ones can travel in one batch.
	type pushItem struct{ local, name, remote string }
	var valid []pushItem
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			res.Failed = append(res.Failed, androidPushFailure{Path: p, Error: "找不到檔案"})
			continue
		}
		if info.IsDir() {
			res.Failed = append(res.Failed, androidPushFailure{Path: p, Error: "不支援資料夾，請拖曳檔案"})
			continue
		}
		name := filepath.Base(p)
		if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
			res.Failed = append(res.Failed, androidPushFailure{Path: p, Error: "無效的檔案名稱"})
			continue
		}
		valid = append(valid, pushItem{local: p, name: name, remote: androidDownloadDir + name})
	}
	if len(valid) == 0 {
		return res, nil
	}

	setProgress := func(done int, current string) {
		m.mu.Lock()
		m.pushDone = done
		m.pushCurrent = current
		m.mu.Unlock()
	}
	m.mu.Lock()
	m.pushTotal = len(valid)
	if len(valid) == 1 {
		m.pushCurrent = valid[0].name
	} else {
		m.pushCurrent = fmt.Sprintf("%d 個檔案", len(valid))
	}
	m.mu.Unlock()

	// scan reports one pushed file to the media scanner and records it.
	scan := func(item pushItem) {
		if ctrl := sess.Control(); ctrl != nil {
			if err := ctrl.ScanFile(item.remote); err != nil {
				// The file is on the phone; only the media-scanner hint failed.
				m.log.Printf("android: scan file %s: %v", item.remote, err)
			}
		}
		res.Pushed = append(res.Pushed, item.name)
	}

	if len(valid) == 1 {
		item := valid[0]
		err := adbPushFile(ctx, client, serial, item.local, item.remote)
		setProgress(1, item.name)
		if err != nil {
			res.Failed = append(res.Failed, androidPushFailure{Path: item.local, Error: err.Error()})
			return res, nil
		}
		scan(item)
		return res, nil
	}

	locals := make([]string, len(valid))
	for i, item := range valid {
		locals[i] = item.local
	}
	batchErr := adbPushMany(ctx, client, serial, locals, androidDownloadDir)
	if batchErr == nil {
		setProgress(len(valid), "")
		for _, item := range valid {
			scan(item)
		}
		return res, nil
	}
	m.log.Printf("android: batch push failed, retrying per file: %v", batchErr)
	for i, item := range valid {
		setProgress(i, item.name)
		err := adbPushFile(ctx, client, serial, item.local, item.remote)
		setProgress(i+1, item.name)
		if err != nil {
			res.Failed = append(res.Failed, androidPushFailure{Path: item.local, Error: err.Error()})
			continue
		}
		scan(item)
	}
	return res, nil
}

// pcm16le converts little-endian signed 16-bit PCM bytes to samples.
func pcm16le(data []byte) []int16 {
	return pcm16leInto(make([]int16, len(data)/2), data)
}

// pcm16leInto converts data into dst (len(dst) == len(data)/2) and returns it.
func pcm16leInto(dst []int16, data []byte) []int16 {
	for i := range dst {
		dst[i] = int16(binary.LittleEndian.Uint16(data[i*2:]))
	}
	return dst
}

// screenstartError turns the common adb failures into what the user can act on.
func screenstartError(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "unauthorized"):
		return errors.New("裝置尚未授權：請在 Android 手機上允許 USB 偵錯")
	case strings.Contains(msg, "no devices"), strings.Contains(msg, "device not found"), strings.Contains(msg, "not found"):
		return fmt.Errorf("找不到指定的 Android 裝置：%w", err)
	case strings.Contains(msg, "more than one device"):
		return fmt.Errorf("連接了多台裝置，請指定序號：%w", err)
	}
	return err
}

func (m *androidManager) fail(gen uint64, err error) {
	m.mu.Lock()
	if m.gen != gen {
		m.mu.Unlock()
		return
	}
	m.phase = androidError
	m.errMsg = err.Error()
	m.reason = ""
	m.mu.Unlock()
	m.log.Printf("android: %v", err)
}

func (m *androidManager) clear(gen uint64) {
	m.finish(gen, false)
}

// finish drops the session bookkeeping once the session owned by gen has been
// closed. keepError preserves the androidError phase and errMsg that fail
// recorded so the next /api/state poll reports a stream that ended on its
// own; Stop already moved to a newer generation and is ignored.
func (m *androidManager) finish(gen uint64, keepError bool) {
	m.mu.Lock()
	if m.gen != gen {
		m.mu.Unlock()
		return
	}
	if !keepError {
		m.phase = androidIdle
		m.reason = ""
	}
	m.sess = nil
	m.width, m.height = 0, 0
	m.audio = false
	m.displayOff = false
	m.mu.Unlock()
	if m.live != nil {
		m.live.SourceEnded(recordSourceAndroid)
	}
}

// Stop ends the session, if any, and returns once its goroutine can no longer
// publish: the audio pump is joined before the session goroutine returns and
// Stop waits for it. It is safe to call repeatedly.
func (m *androidManager) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	sess := m.sess
	done := m.runDone
	// An idle manager owns nothing: /api/android/disconnect and the AirPlay
	// preemption both call Stop unconditionally, and resetting the shared sink
	// (or stopping a recording) then would tear down the live AirPlay stream.
	active := m.phase != androidIdle || cancel != nil || sess != nil
	m.cancel = nil
	m.sess = nil
	if m.phase != androidIdle {
		m.phase = androidIdle
		m.reason = ""
	}
	m.audio = false
	m.displayOff = false
	m.gen++
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if sess != nil {
		_ = sess.Close()
	}
	if done != nil {
		<-done
	}
	if !active {
		return
	}
	// End an Android-owned recording before the sink reset below, so it gets
	// the reason instead of the generic ResetStream stop. Only an Android
	// recording ends here: an idle /api/android/disconnect or an AirPlay
	// session taking the display must not stop an AirPlay recording.
	if m.rec != nil {
		m.rec.StopSource(recordSourceAndroid, "Android 鏡像已結束")
	}
	if m.sink != nil {
		m.sink.ResetStream()
	}
	if m.live != nil {
		m.live.SourceEnded(recordSourceAndroid)
	}
}

// RequestKeyframe asks the scrcpy server to restart the video encoder, so a
// configuration packet and an IDR frame arrive at once. A recording started on
// a static phone screen would otherwise wait for the next screen change before
// scrcpy sends anything at all.
func (m *androidManager) RequestKeyframe() {
	m.mu.Lock()
	sess := m.sess
	live := m.phase == androidLive
	m.mu.Unlock()
	if sess == nil || !live {
		return
	}
	if ctrl := sess.Control(); ctrl != nil {
		if err := ctrl.RequestKeyframe(); err != nil {
			m.log.Printf("android: request keyframe: %v", err)
		}
	}
}

// Active reports whether a session is starting or running.
func (m *androidManager) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.phase == androidConnecting || m.phase == androidLive
}

// Status is the manager's state as /api/state reports it.
func (m *androidManager) Status() apiAndroid {
	m.mu.Lock()
	defer m.mu.Unlock()
	return apiAndroid{
		Phase:       m.phase,
		Reason:      m.reason,
		Error:       m.errMsg,
		Serial:      m.serial,
		Model:       m.model,
		Device:      m.device,
		Width:       m.width,
		Height:      m.height,
		Audio:       m.audio,
		DisplayOff:  m.displayOff,
		PushTotal:   m.pushTotal,
		PushDone:    m.pushDone,
		PushCurrent: m.pushCurrent,
	}
}

// SetDisplayPower blanks or restores the phone panel without ending the
// session. While the panel is off the picture keeps streaming, and mouse,
// keyboard and touch injection keep reaching the device — scrcpy's "turn
// screen off" mode, not a POWER press, so the phone stays awake and unlocked.
func (m *androidManager) SetDisplayPower(on bool) error {
	m.mu.Lock()
	sess := m.sess
	live := m.phase == androidLive
	m.mu.Unlock()
	if sess == nil || !live {
		return errors.New("沒有進行中的 Android 工作階段")
	}
	if err := sess.SetDisplayPower(on); err != nil {
		return err
	}
	// Copy the session's authoritative flag instead of !on: concurrent
	// toggles serialise inside the session, and the older request resuming
	// last must not restore its own stale target over the newer state.
	m.mu.Lock()
	if m.sess == sess {
		m.displayOff = sess.DisplayOff()
	}
	m.mu.Unlock()
	if on {
		m.log.Printf("android: display on")
	} else {
		m.log.Printf("android: display off — mirroring and input stay live")
	}
	return nil
}

// Input injection. The UI sends one message per pointer or key event; the
// controller serialises them onto the scrcpy control socket.

type androidInput struct {
	Kind     string  `json:"kind"` // touch | scroll | key | text | back | home | appswitch | rotate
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

func (m *androidManager) Input(in androidInput) error {
	m.mu.Lock()
	sess := m.sess
	live := m.phase == androidLive
	displayOff := m.displayOff
	m.mu.Unlock()
	if sess == nil || !live {
		return errors.New("沒有進行中的 Android 工作階段")
	}
	ctrl := sess.Control()
	if ctrl == nil {
		return errors.New("Android 控制通道未建立")
	}
	info := sess.Info()
	w, h := info.Width, info.Height
	if w <= 0 || h <= 0 {
		return errors.New("Android 畫面尺寸未知")
	}
	clamp := func(v, lo, hi int) int {
		if v < lo {
			return lo
		}
		if v > hi {
			return hi
		}
		return v
	}
	x, y := clamp(in.X, 0, w-1), clamp(in.Y, 0, h-1)

	switch in.Kind {
	case "touch":
		pressure := float32(in.Pressure)
		if pressure <= 0 {
			pressure = 1
		}
		switch in.Action {
		case "down":
			return ctrl.Touch(scrcpy.TouchDown, scrcpy.PointerIDMouse, x, y, w, h, pressure, 1)
		case "move":
			return ctrl.Touch(scrcpy.TouchMove, scrcpy.PointerIDMouse, x, y, w, h, pressure, 1)
		case "up":
			return ctrl.Touch(scrcpy.TouchUp, scrcpy.PointerIDMouse, x, y, w, h, 0, 0)
		}
		return fmt.Errorf("未知的觸控動作 %q", in.Action)
	case "scroll":
		// scrcpy's scroll units run from -16 to 16; one wheel notch is a few.
		clampScroll := func(v float64) float32 {
			if v > 16 {
				return 16
			}
			if v < -16 {
				return -16
			}
			return float32(v)
		}
		return ctrl.Scroll(x, y, w, h, clampScroll(in.DX), clampScroll(in.DY))
	case "key":
		action := scrcpy.KeyDown
		if in.Action == "up" {
			action = scrcpy.KeyUp
		}
		return ctrl.Key(action, in.Keycode, in.Repeat, in.Meta)
	case "text":
		return ctrl.Text(in.Text)
	case "back":
		// With the panel blanked, BackOrScreenOn would press POWER and wake
		// it; inject a plain BACK so the phone stays dark.
		if displayOff {
			if err := ctrl.Key(scrcpy.KeyDown, keycodeBack, 0, 0); err != nil {
				return err
			}
			return ctrl.Key(scrcpy.KeyUp, keycodeBack, 0, 0)
		}
		if err := ctrl.BackOrScreenOn(scrcpy.KeyDown); err != nil {
			return err
		}
		return ctrl.BackOrScreenOn(scrcpy.KeyUp)
	case "home":
		if err := ctrl.Key(scrcpy.KeyDown, keycodeHome, 0, 0); err != nil {
			return err
		}
		return ctrl.Key(scrcpy.KeyUp, keycodeHome, 0, 0)
	case "appswitch":
		if err := ctrl.Key(scrcpy.KeyDown, keycodeAppSwitch, 0, 0); err != nil {
			return err
		}
		return ctrl.Key(scrcpy.KeyUp, keycodeAppSwitch, 0, 0)
	case "rotate":
		return ctrl.Rotate()
	}
	return fmt.Errorf("未知的輸入類型 %q", in.Kind)
}

var (
	serialPattern  = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	addressPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+:[0-9]{1,5}$`)
)

func validAndroidSerial(serial string) error {
	if !serialPattern.MatchString(serial) || strings.HasPrefix(serial, "-") {
		return errors.New("無效的裝置序號")
	}
	return nil
}

func validAndroidAddress(address string) error {
	if !addressPattern.MatchString(address) || strings.HasPrefix(address, "-") {
		return errors.New("無效的無線位址，格式應為 IP:連接埠")
	}
	_, portText, ok := strings.Cut(address, ":")
	if !ok {
		return errors.New("無效的無線位址，格式應為 IP:連接埠")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("無線位址的連接埠必須在 1 到 65535 之間")
	}
	return nil
}
