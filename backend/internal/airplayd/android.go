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
	// push state of a file push in flight (android.push): one push
	// runs at a time, and the progress is cleared when it returns.
	pushing     bool
	pushTotal   int
	pushDone    int
	pushCurrent string
}

// apiAndroid is the Android half of state.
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
	normalized, err := normalizeAndroidAddress(address)
	if err != nil {
		return err
	}
	client, err := m.androidClient()
	if err != nil {
		return err
	}
	return client.Connect(ctx, normalized)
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
	normalized, err := normalizeAndroidAddress(address)
	if err != nil {
		return "", err
	}
	if !regexp.MustCompile(`^[0-9]{6}$`).MatchString(code) {
		return "", errors.New("配對碼必須是 6 位數字")
	}
	client, err := m.androidClient()
	if err != nil {
		return "", err
	}
	return client.Pair(ctx, normalized, code)
}

// Connect starts a session and returns immediately; the UI follows the phase
// through state. Devices reach Connect only after a successful list.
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
		defer cancel() // a session that ends on its own releases its context too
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
	// Start returns as soon as the video handshake completes; the audio header
	// is still being read asynchronously. Use the current snapshot only to seed
	// the state — runAudio publishes the authoritative audio-ready flag.
	_, audioOK := sess.AudioInfo()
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
	m.audio = audioOK
	m.mu.Unlock()
	m.log.Printf("android: session live (%s, %s %dx%d)", serial, info.Codec, info.Width, info.Height)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	// pumpWG joins the audio and clipboard pumps: both read from the session,
	// which is closed before the wait below, so they exit promptly.
	var pumpWG sync.WaitGroup
	if opt.Audio {
		pumpWG.Add(1)
		go func() {
			defer pumpWG.Done()
			m.runAudio(runCtx, gen, sess)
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
	// m.audio is read under m.mu so an audio header that resolved in the
	// meantime is reflected in the claimed stream shape.
	m.mu.Lock()
	if m.gen == gen && m.phase == androidLive && m.live != nil {
		withAudio := m.audio
		m.live.SetSource(recordSourceAndroid, false, withAudio)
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

// androidAudioSession is the audio half of a scrcpy session runAudio needs;
// tests feed it deterministic header results and packets without a device.
type androidAudioSession interface {
	AudioWait(ctx context.Context) (scrcpy.AudioInfo, bool, error)
	ReadAudio(ctx context.Context) (scrcpy.AudioPacket, error)
}

// runAudio waits for scrcpy's asynchronous audio codec header, publishes the
// audio-ready state (and flips the live output to carry audio), then runs
// pumpAudio until the session ends. An unusable or missing audio stream is
// logged and leaves the video session running.
func (m *androidManager) runAudio(ctx context.Context, gen uint64, sess androidAudioSession) {
	info, ok, err := sess.AudioWait(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Printf("android: audio unavailable: %v", err)
		}
		return
	}
	if !ok {
		m.log.Printf("android: device provided no audio stream; mirroring without sound")
		return
	}
	m.mu.Lock()
	current := m.gen == gen && m.phase == androidLive
	if current {
		m.audio = true
		if m.live != nil {
			m.live.SetSource(recordSourceAndroid, false, true)
		}
	}
	m.mu.Unlock()
	if !current {
		return
	}
	m.log.Printf("android: audio %s %d Hz %d ch", info.Codec, info.SampleRate, info.Channels)
	if m.speaker == nil {
		return
	}
	m.pumpAudio(ctx, sess)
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
	// Installed lists the .apk files that were installed on the device. Each
	// installed name is also listed in Pushed.
	Installed []string `json:"installed,omitempty"`
	// Renamed reports files whose stored name changed because an earlier file
	// in the same drop already used that name (compared case-insensitively).
	Renamed []androidPushRename `json:"renamed,omitempty"`
}

type androidPushFailure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// androidPushRename maps a dropped file's original name to the numbered name
// it was stored or installed under.
type androidPushRename struct {
	From string `json:"from"`
	To   string `json:"to"`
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

// adbInstallAPK installs one .apk on the device; a variable so tests can record
// and fail installations without a real adb executable.
var adbInstallAPK = func(ctx context.Context, client *adb.Client, serial, local string) error {
	return client.Install(ctx, serial, local)
}

// isAndroidAPKName reports whether name is an Android package archive (.apk,
// compared case-insensitively) with a non-empty stem.
func isAndroidAPKName(name string) bool {
	ext := filepath.Ext(name)
	return len(name) > len(ext) && strings.EqualFold(ext, ".apk")
}

// androidAPKInstallPath returns a spelling of local whose extension is the
// lowercase ".apk" that adb recognizes. On Windows the filesystem is
// case-insensitive, so swapping the extension spelling names the same file
// without copying it; on a case-sensitive volume it falls back to the
// original path.
func androidAPKInstallPath(local string) string {
	ext := filepath.Ext(local)
	if ext == ".apk" {
		return local
	}
	alt := strings.TrimSuffix(local, ext) + ".apk"
	if info, err := os.Stat(alt); err == nil && !info.IsDir() {
		return alt
	}
	return local
}

// androidUniqueName returns name, or "stem (n).ext" with the smallest n >= 2
// whose case-folded form is not already in used, and records the choice in
// used. Dropping two files named photo.jpg (or PHOTO.JPG) from different
// folders therefore stores the second as "photo (2).jpg" instead of silently
// overwriting the first.
func androidUniqueName(name string, used map[string]bool) string {
	key := strings.ToLower(name)
	if !used[key] {
		used[key] = true
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		// Dotfiles such as ".env": filepath.Ext treats the whole name as the
		// extension, so number the whole name instead.
		stem, ext = name, ""
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s (%d)%s", stem, n, ext)
		k := strings.ToLower(candidate)
		if !used[k] {
			used[k] = true
			return candidate
		}
	}
}

// androidInstallHints turns common Package Manager failure codes into what the
// user can do about them.
var androidInstallHints = map[string]string{
	"INSTALL_FAILED_VERSION_DOWNGRADE":               "裝置上已安裝較新版本，請先解除安裝舊版再安裝",
	"INSTALL_FAILED_UPDATE_INCOMPATIBLE":             "簽章與裝置上的版本不符，請先解除安裝舊版",
	"INSTALL_FAILED_ALREADY_EXISTS":                  "裝置上已有相同套件",
	"INSTALL_FAILED_INSUFFICIENT_STORAGE":            "裝置儲存空間不足",
	"INSTALL_FAILED_USER_RESTRICTED":                 "裝置拒絕安裝，請在手機上允許透過 USB 安裝",
	"INSTALL_FAILED_INVALID_APK":                     "APK 檔案無效或已損壞",
	"INSTALL_FAILED_NO_MATCHING_ABIS":                "裝置的 CPU 架構不支援此 APK",
	"INSTALL_FAILED_INVALID_INSTALL_LOCATION":        "裝置不允許安裝到指定位置",
	"INSTALL_FAILED_VERIFICATION_FAILURE":            "裝置的安裝驗證失敗",
	"INSTALL_FAILED_TEST_ONLY":                       "此 APK 僅供測試，不能一般安裝",
	"INSTALL_FAILED_ABORTED":                         "裝置中止了安裝（請確認手機上的安裝提示）",
	"INSTALL_FAILED_CONFLICTING_PROVIDER":            "裝置上已安裝使用相同內容提供者的其他 App",
	"INSTALL_FAILED_DUPLICATE_PERMISSION":            "裝置上已有 App 宣告了相同權限",
	"INSTALL_FAILED_MISSING_SHARED_LIBRARY":          "裝置缺少此 App 需要的系統程式庫",
	"INSTALL_FAILED_UID_CHANGED":                     "此 App 的舊資料與新版本不相容，請先解除安裝舊版",
	"INSTALL_PARSE_FAILED_MANIFEST_MALFORMED":        "APK 的資訊清單格式錯誤",
	"INSTALL_PARSE_FAILED_NOT_APK":                   "檔案不是有效的 APK",
	"INSTALL_PARSE_FAILED_NO_CERTIFICATES":           "APK 未簽章",
	"INSTALL_PARSE_FAILED_INCONSISTENT_CERTIFICATES": "APK 的簽章不一致",
}

// androidInstallError turns an adb install failure into a message the UI can
// show, preferring a hint for known INSTALL_* status codes.
func androidInstallError(err error) string {
	var ie *adb.InstallError
	if errors.As(err, &ie) {
		hint := androidInstallHints[ie.Code]
		if hint == "" && strings.HasPrefix(ie.Code, "INSTALL_PARSE_FAILED_") {
			hint = "APK 無法解析（檔案可能不完整或格式錯誤）"
		}
		switch {
		case hint != "" && ie.Detail != "":
			return fmt.Sprintf("安裝失敗：%s（%s：%s）", hint, ie.Code, ie.Detail)
		case hint != "":
			return fmt.Sprintf("安裝失敗：%s（%s）", hint, ie.Code)
		default:
			return "安裝失敗：" + ie.Error()
		}
	}
	return "安裝失敗：" + err.Error()
}

// PushFiles sends local files to the device's Download folder and asks the
// media scanner to index them, so they show up in the gallery and file apps.
// Dropped .apk files are installed with `adb install -r` instead of copied (and
// are not media-scanned). Several valid non-APK files travel in one batched adb
// push; if the batch fails as a whole, the files are retried one by one so
// failures stay attributed per file. Every file is attempted; per-file failures
// are reported in Failed. Files duplicated within one drop (case-insensitive)
// are stored under a numbered name ("photo (2).jpg") and reported in Renamed.
// An error is returned only when another push is already running, there is no
// live session, or adb is unavailable. While a push runs, its progress is
// reported in state (apiAndroid.PushTotal/PushDone/PushCurrent).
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

	// Validate every path first. Duplicate names within the drop are numbered
	// so one file never overwrites another from the same drag-and-drop.
	type pushItem struct {
		local, name, origName, remote string
		apk                           bool
		succeeded                     bool
		failed                        bool
		errMsg                        string
	}
	var valid []pushItem
	usedNames := make(map[string]bool, len(paths))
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
		origName := filepath.Base(p)
		if origName == "" || origName == "." || origName == ".." || origName == string(filepath.Separator) {
			res.Failed = append(res.Failed, androidPushFailure{Path: p, Error: "無效的檔案名稱"})
			continue
		}
		name := androidUniqueName(origName, usedNames)
		valid = append(valid, pushItem{
			local:    p,
			name:     name,
			origName: origName,
			remote:   androidDownloadDir + name,
			apk:      isAndroidAPKName(name),
		})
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

	// scanRemote asks the media scanner to index one pushed file.
	scanRemote := func(item pushItem) {
		if ctrl := sess.Control(); ctrl != nil {
			if err := ctrl.ScanFile(item.remote); err != nil {
				// The file is on the phone; only the media-scanner hint failed.
				m.log.Printf("android: scan file %s: %v", item.remote, err)
			}
		}
	}
	markFailed := func(idx int, msg string) {
		valid[idx].failed = true
		valid[idx].errMsg = msg
	}
	markOK := func(idx int) { valid[idx].succeeded = true }

	var fileIdx, apkIdx []int
	for i, item := range valid {
		if item.apk {
			apkIdx = append(apkIdx, i)
		} else {
			fileIdx = append(fileIdx, i)
		}
	}

	done := 0
	// pushPerFile sends each non-APK file in its own adb push with its explicit
	// remote path, so renamed duplicates land under their numbered names and
	// failures stay attributed per file.
	pushPerFile := func() {
		for _, idx := range fileIdx {
			item := valid[idx]
			setProgress(done, item.name)
			err := adbPushFile(ctx, client, serial, item.local, item.remote)
			done++
			setProgress(done, item.name)
			if err != nil {
				markFailed(idx, err.Error())
				continue
			}
			markOK(idx)
			scanRemote(item)
		}
	}
	// Non-APK files: one per-file push, or one batched push with a per-file
	// fallback when the batch fails as a whole. A batch push names each remote
	// file after its local basename, so a drop containing a renamed duplicate
	// must use per-file pushes to keep the numbered remote names.
	switch len(fileIdx) {
	case 0:
	case 1:
		pushPerFile()
	default:
		canBatch := true
		for _, idx := range fileIdx {
			if valid[idx].name != valid[idx].origName {
				canBatch = false
				break
			}
		}
		if !canBatch {
			pushPerFile()
			break
		}
		locals := make([]string, len(fileIdx))
		for i, idx := range fileIdx {
			locals[i] = valid[idx].local
		}
		batchErr := adbPushMany(ctx, client, serial, locals, androidDownloadDir)
		if batchErr == nil {
			done = len(fileIdx)
			setProgress(done, "")
			for _, idx := range fileIdx {
				markOK(idx)
				scanRemote(valid[idx])
			}
		} else {
			m.log.Printf("android: batch push failed, retrying per file: %v", batchErr)
			pushPerFile()
		}
	}

	// APK files: install each with adb install -r. They never land in Download
	// and are not media-scanned.
	for _, idx := range apkIdx {
		item := valid[idx]
		setProgress(done, item.name)
		err := adbInstallAPK(ctx, client, serial, androidAPKInstallPath(item.local))
		done++
		setProgress(done, item.name)
		if err != nil {
			markFailed(idx, androidInstallError(err))
			continue
		}
		markOK(idx)
	}

	// Assemble the result in the original drop order.
	for _, item := range valid {
		if item.failed {
			res.Failed = append(res.Failed, androidPushFailure{Path: item.local, Error: item.errMsg})
			continue
		}
		if !item.succeeded {
			continue
		}
		res.Pushed = append(res.Pushed, item.name)
		if item.apk {
			res.Installed = append(res.Installed, item.name)
		}
		if item.name != item.origName {
			res.Renamed = append(res.Renamed, androidPushRename{From: item.origName, To: item.name})
		}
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
// recorded so the next state poll reports a stream that ended on its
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
	// An idle manager owns nothing: android.disconnect and the AirPlay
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
	// recording ends here: an idle android.disconnect or an AirPlay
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

// Status is the manager's state as state reports it.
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

// Input injection. The UI sends pointer or key events, either one per request
// or as an ordered batch; the controller serialises them onto the scrcpy
// control socket.

// maxAndroidInputBatch caps the events one android.input batch may
// carry, so a runaway UI batch cannot hold the control handler or the
// socket indefinitely.
const maxAndroidInputBatch = 64

type androidInput struct {
	// Kind is one of touch | scroll | key | text | paste | clipboard | back |
	// home | appswitch | rotate. "paste" and "clipboard" both set the device
	// clipboard to Text and ask the focused field to paste it (SET_CLIPBOARD
	// with paste=true). Text and clipboard payloads are truncated at a UTF-8
	// boundary to the scrcpy protocol limits (300 bytes for inject-text, the
	// control message maximum for the clipboard).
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
	case "paste", "clipboard":
		// Set the device clipboard to the supplied text and ask the focused
		// field to paste it. Empty text sends nothing; oversized text is
		// truncated at a UTF-8 boundary by the controller.
		return ctrl.SetClipboard(in.Text, true)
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

// InputBatch applies a batch of input events in order, without any delay
// between them, and stops at the first event the session rejects. Events
// already applied stay applied; the error names the failing position so the UI
// can tell how much of the batch reached the device.
func (m *androidManager) InputBatch(events []androidInput) error {
	for i, in := range events {
		if err := m.Input(in); err != nil {
			return fmt.Errorf("第 %d 個輸入事件失敗：%w", i+1, err)
		}
	}
	return nil
}

var (
	serialPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
)

func validAndroidSerial(serial string) error {
	if serial == "" || len(serial) > 128 || strings.HasPrefix(serial, "-") {
		return errors.New("無效的裝置序號")
	}
	if serialPattern.MatchString(serial) {
		return nil
	}
	// A wireless IPv6 device's serial is its bracketed endpoint, for example
	// "[fe80::1%wlan0]:5555"; accept it when it is a valid adb endpoint.
	if strings.HasPrefix(serial, "[") {
		if _, _, err := adb.ParseEndpoint(serial); err == nil {
			return nil
		}
	}
	return errors.New("無效的裝置序號")
}

// normalizeAndroidAddress validates a wireless adb endpoint and returns its
// canonical host:port form. IPv4 literals and hostnames are preserved;
// bracketed IPv6 literals with an optional %zone are accepted as written.
func normalizeAndroidAddress(address string) (string, error) {
	normalized, err := adb.NormalizeEndpoint(address)
	switch {
	case err == nil:
		return normalized, nil
	case errors.Is(err, adb.ErrInvalidPort):
		return "", errors.New("無線位址的連接埠必須在 1 到 65535 之間")
	default:
		return "", errors.New("無效的無線位址，格式應為 IP:連接埠")
	}
}

func validAndroidAddress(address string) error {
	_, err := normalizeAndroidAddress(address)
	return err
}
