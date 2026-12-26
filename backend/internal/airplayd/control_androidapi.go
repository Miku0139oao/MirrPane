package airplayd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/scrcpy"
)

// maxAndroidInputParams bounds android.input params. A full batch of pointer
// or key events is only a few KiB; the headroom covers batches carrying text
// or a maximum-size clipboard payload (~256 KiB before JSON escaping).
const maxAndroidInputParams = 512 << 10

// decodeAndroidInputParams parses the android.input params. Two formats are
// accepted: the original single event (one androidInput object at the top
// level) and a batch {"events":[{...},...]} of at most maxAndroidInputBatch
// events. Unknown fields and trailing data are rejected in both forms, and a
// batch must not also carry top-level event fields. The batch flag tells the
// caller which format was used so a single event keeps its exact legacy
// answer.
func decodeAndroidInputParams(params json.RawMessage) (events []androidInput, batch bool, err error) {
	if len(params) > maxAndroidInputParams {
		return nil, false, airplayrpc.BadRequest("invalid request: params too large")
	}
	var req struct {
		androidInput
		Events json.RawMessage `json:"events"`
	}
	decoder := json.NewDecoder(bytes.NewReader(params))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return nil, false, airplayrpc.BadRequest("invalid request: %s", err.Error())
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, false, airplayrpc.BadRequest("invalid request")
	}
	if len(req.Events) == 0 {
		return []androidInput{req.androidInput}, false, nil
	}
	if req.androidInput != (androidInput{}) {
		return nil, false, airplayrpc.BadRequest("invalid request: 'events' cannot be combined with a top-level event")
	}
	// Decode the event array through RawMessages so the batch size is checked
	// before allocating one androidInput per element, and so every element is
	// decoded with DisallowUnknownFields just like the single-event format.
	var raw []json.RawMessage
	eventsDecoder := json.NewDecoder(bytes.NewReader(req.Events))
	if err := eventsDecoder.Decode(&raw); err != nil {
		return nil, false, airplayrpc.BadRequest("invalid request: %s", err.Error())
	}
	if len(raw) == 0 {
		return nil, false, airplayrpc.BadRequest("invalid request: 'events' must not be empty")
	}
	if len(raw) > maxAndroidInputBatch {
		return nil, false, airplayrpc.BadRequest("一次最多送出 %d 個輸入事件", maxAndroidInputBatch)
	}
	events = make([]androidInput, len(raw))
	for i, item := range raw {
		eventDecoder := json.NewDecoder(bytes.NewReader(item))
		eventDecoder.DisallowUnknownFields()
		if err := eventDecoder.Decode(&events[i]); err != nil {
			return nil, false, airplayrpc.BadRequest("invalid request: event %d: %v", i+1, err)
		}
	}
	return events, true, nil
}

func (a *controlAPI) androidUnavailable() error {
	return airplayrpc.Unavailable("Android 控制不可用")
}

func (a *controlAPI) handleAndroidDevices(ctx context.Context, _ json.RawMessage) (any, error) {
	if a.am == nil {
		return nil, a.androidUnavailable()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	devices, err := a.am.Devices(ctx)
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
	return resp, nil
}

func (a *controlAPI) handleAndroidWireless(ctx context.Context, params json.RawMessage) (any, error) {
	if a.am == nil {
		return nil, a.androidUnavailable()
	}
	var req struct {
		Address string `json:"address"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := a.am.Wireless(ctx, req.Address); err != nil {
		return nil, airplayrpc.BadRequest("%s", err.Error())
	}
	return apiOK, nil
}

func (a *controlAPI) handleAndroidMdns(ctx context.Context, _ json.RawMessage) (any, error) {
	if a.am == nil {
		return nil, a.androidUnavailable()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	services, err := a.am.MdnsServices(ctx)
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
	return resp, nil
}

func (a *controlAPI) handleAndroidPair(ctx context.Context, params json.RawMessage) (any, error) {
	if a.am == nil {
		return nil, a.androidUnavailable()
	}
	var req struct {
		Address string `json:"address"`
		Code    string `json:"code"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	guid, err := a.am.Pair(ctx, req.Address, req.Code)
	if err != nil {
		return nil, airplayrpc.BadRequest("%s", err.Error())
	}
	return struct {
		OK   bool   `json:"ok"`
		GUID string `json:"guid,omitempty"`
	}{OK: true, GUID: guid}, nil
}

func (a *controlAPI) handleAndroidConnect(_ context.Context, params json.RawMessage) (any, error) {
	if a.am == nil {
		return nil, a.androidUnavailable()
	}
	var req struct {
		Serial     string `json:"serial"`
		MaxSize    int    `json:"maxSize"`
		MaxFPS     int    `json:"maxFps"`
		BitRate    int    `json:"bitRate"`
		KeepActive bool   `json:"keepActive"`
		// ClipboardSync syncs text between the PC and the device's clipboard;
		// omitted means on.
		ClipboardSync *bool `json:"clipboardSync"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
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
	if err := a.am.Connect(req.Serial, opt); err != nil {
		return nil, airplayrpc.Conflict("%s", err.Error())
	}
	return apiOK, nil
}

func (a *controlAPI) handleAndroidDisconnect(_ context.Context, _ json.RawMessage) (any, error) {
	if a.am == nil {
		return nil, a.androidUnavailable()
	}
	a.am.Stop()
	return apiOK, nil
}

// handleAndroidInput forwards pointer, key or navigation events to the
// Android device: either one event at the top level or an ordered batch
// {"events":[...]} of up to maxAndroidInputBatch events. A batch stops at the
// first event the session rejects and reports that error; earlier events stay
// applied.
func (a *controlAPI) handleAndroidInput(_ context.Context, params json.RawMessage) (any, error) {
	if a.am == nil {
		return nil, a.androidUnavailable()
	}
	events, batch, err := decodeAndroidInputParams(params)
	if err != nil {
		return nil, err
	}
	if batch {
		err = a.am.InputBatch(events)
	} else {
		err = a.am.Input(events[0])
	}
	if err != nil {
		return nil, airplayrpc.Conflict("%s", err.Error())
	}
	return apiOK, nil
}

// handleAndroidDisplay blanks or restores the phone panel while the session
// stays live. A dedicated method (not the fire-and-forget input queue) lets
// the UI report failures and keeps the toggle state authoritative.
func (a *controlAPI) handleAndroidDisplay(_ context.Context, params json.RawMessage) (any, error) {
	if a.am == nil {
		return nil, a.androidUnavailable()
	}
	var req struct {
		On *bool `json:"on"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return nil, err
	}
	if req.On == nil {
		return nil, airplayrpc.BadRequest("missing 'on'")
	}
	if err := a.am.SetDisplayPower(*req.On); err != nil {
		return nil, airplayrpc.Conflict("%s", err.Error())
	}
	return apiOK, nil
}

// handleAndroidPush copies files dropped on the Android window into the
// phone's Download folder over adb and asks the media scanner to index them.
// The answer lists what succeeded and what failed per file.
func (a *controlAPI) handleAndroidPush(ctx context.Context, params json.RawMessage) (any, error) {
	if a.am == nil {
		return nil, a.androidUnavailable()
	}
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := decodeParams(params, &req, maxAndroidPushBody); err != nil {
		return nil, err
	}
	if len(req.Paths) == 0 {
		return nil, airplayrpc.BadRequest("missing 'paths'")
	}
	if len(req.Paths) > maxAndroidPushFiles {
		return nil, airplayrpc.BadRequest("一次最多傳送 %d 個檔案", maxAndroidPushFiles)
	}
	ctx, cancel := context.WithTimeout(ctx, androidPushTimeout)
	defer cancel()
	res, err := a.am.PushFiles(ctx, req.Paths)
	if err != nil {
		return nil, airplayrpc.Conflict("%s", err.Error())
	}
	return struct {
		OK bool `json:"ok"`
		androidPushResult
	}{OK: true, androidPushResult: res}, nil
}
