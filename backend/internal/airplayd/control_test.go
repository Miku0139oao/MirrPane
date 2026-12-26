package airplayd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/trust"
)

func TestControlUnknownMethodAndMalformedParams(t *testing.T) {
	api := newTestAPIHandler(&trustResetControl{})
	_, err := api.Handle(context.Background(), "no.such.method", nil)
	wantControlError(t, err, airplayrpc.CodeMethodNotFound, "no.such.method")

	// Params that are not a JSON object cannot be decoded by any method.
	_, err = controlCall(t, api, "audio.set", `not json`)
	wantControlError(t, err, airplayrpc.CodeBadRequest, "invalid request")
	_, err = controlCall(t, api, "audio.set", `{"muted":true}{"muted":false}`)
	wantControlError(t, err, airplayrpc.CodeBadRequest, "invalid request")
}

func TestControlStateExposesAllSanitizedPendingSenders(t *testing.T) {
	first := trust.Fingerprint([]byte("first"))
	second := trust.Fingerprint([]byte("second"))
	control := &trustResetControl{pending: []receiver.PendingSender{
		{Fingerprint: first, Remote: "192.168.1.20", AgeSeconds: 3, Label: "  iPhone\n\u202e" + strings.Repeat("界", 100), Model: "iPhone18,2"},
		{Fingerprint: "bad-fingerprint", Remote: "192.168.1.99", AgeSeconds: 1},
		{Fingerprint: second, Remote: "192.168.1.21\x1b", AgeSeconds: -5, Label: "\x00"},
	}}
	raw := mustControl(t, newTestAPIHandler(control), "state", nil)
	var body apiState
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body.PendingSender == nil || body.PendingSender.Fingerprint != first {
		t.Fatalf("pendingSender = %+v, want first/newest", body.PendingSender)
	}
	if len(body.PendingSenders) != 2 || body.PendingSenders[0].Fingerprint != first || body.PendingSenders[1].Fingerprint != second {
		t.Fatalf("pendingSenders = %+v", body.PendingSenders)
	}
	got := body.PendingSenders[0]
	if len([]rune(got.Label)) != apiPendingLabelRunes || strings.ContainsAny(got.Label, "\n\u202e") || got.Model != "iPhone18,2" {
		t.Fatalf("label/model not sanitized: %+v", got)
	}
	last := body.PendingSenders[1]
	if last.AgeSeconds != 0 || strings.ContainsAny(last.Remote, "\x1b") || last.Label != "" {
		t.Fatalf("second pending sender not sanitized: %+v", last)
	}
}

func TestTrustListAndRevokeMethods(t *testing.T) {
	a := trust.Fingerprint([]byte("sender A"))
	b := trust.Fingerprint([]byte("sender B"))
	firstSeen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	lastSeen := firstSeen.Add(2 * time.Hour)
	control := &trustResetControl{trusted: []trust.TrustedSender{
		{Fingerprint: a, Label: "  Miku\n的 iPhone\u202e" + strings.Repeat("界", 100), Model: "iPhone18,2", LastRemote: "192.168.1.20", FirstSeen: firstSeen, LastSeen: lastSeen},
		{Fingerprint: "not-a-fingerprint", Label: "dropped"},
		{Fingerprint: b},
	}}
	api := newTestAPIHandler(control)

	raw := mustControl(t, api, "trust.list", nil)
	var list struct {
		Senders []struct {
			Fingerprint string `json:"fingerprint"`
			Label       string `json:"label"`
			Model       string `json:"model"`
			LastRemote  string `json:"lastRemote"`
			FirstSeen   string `json:"firstSeen"`
			LastSeen    string `json:"lastSeen"`
		} `json:"senders"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Senders) != 2 || list.Senders[0].Fingerprint != a || list.Senders[1].Fingerprint != b {
		t.Fatalf("trust list = %s", raw)
	}
	s := list.Senders[0]
	if len([]rune(s.Label)) != apiPendingLabelRunes || strings.ContainsAny(s.Label, "\n\u202e") ||
		s.Model != "iPhone18,2" || s.LastRemote != "192.168.1.20" ||
		s.FirstSeen != firstSeen.Format(time.RFC3339) || s.LastSeen != lastSeen.Format(time.RFC3339) {
		t.Fatalf("trust entry = %+v", s)
	}
	if bEntry := list.Senders[1]; bEntry.Label != "" || bEntry.FirstSeen != "" || bEntry.LastSeen != "" {
		t.Fatalf("legacy trust entry = %+v", bEntry)
	}

	// Revoke one: the right fingerprint reaches the receiver.
	out := mustControl(t, api, "trust.revoke", `{"fingerprint":"`+a+`"}`)
	if strings.TrimSpace(string(out)) != `{"ok":true}` {
		t.Fatalf("revoke result = %s", out)
	}
	if len(control.revoked) != 1 || control.revoked[0] != a {
		t.Fatalf("revoke calls = %v", control.revoked)
	}
	remaining := 0
	for _, sender := range control.trusted {
		if sender.Fingerprint == a {
			t.Fatal("revoked fingerprint remained in the mock store")
		}
		if sender.Fingerprint == b {
			remaining++
		}
	}
	if remaining != 1 {
		t.Fatalf("revoke removed the wrong identity: %+v", control.trusted)
	}
	// Repeating the revoke fails as not found, not a silent success.
	_, err := controlCall(t, api, "trust.revoke", `{"fingerprint":"`+a+`"}`)
	wantControlError(t, err, airplayrpc.CodeNotFound, "")
	for _, body := range []string{"", "{}", `{"fingerprint":"bad"}`, `{"fingerprint":"` + a + `","extra":true}`, `{"fingerprint":"` + a + `"}{}`} {
		_, err := controlCall(t, api, "trust.revoke", body)
		wantControlError(t, err, airplayrpc.CodeBadRequest, "")
	}
	for _, tc := range []struct {
		name    string
		control receiverControl
		want    string
	}{
		{"no receiver", nil, airplayrpc.CodeUnavailable},
		{"not found", &trustResetControl{revokeErr: receiver.ErrUnknownTrustedSender}, airplayrpc.CodeNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hh := newTestAPIHandler(tc.control)
			if tc.control == nil {
				_, err := controlCall(t, hh, "trust.list", nil)
				wantControlError(t, err, airplayrpc.CodeUnavailable, "receiver unavailable")
			}
			_, err := controlCall(t, hh, "trust.revoke", `{"fingerprint":"`+a+`"}`)
			wantControlError(t, err, tc.want, "")
		})
	}
}

func TestAudioMethodParamsAreBounded(t *testing.T) {
	api := newTestAPIHandler(&trustResetControl{})
	big := `{"muted":true}` + strings.Repeat(" ", 5000)
	_, err := controlCall(t, api, "audio.set", big)
	wantControlError(t, err, airplayrpc.CodeBadRequest, "params too large")
	// Trailing data after the JSON object is not silently ignored.
	_, err = controlCall(t, api, "audio.set", `{"muted":true}{"muted":false}`)
	wantControlError(t, err, airplayrpc.CodeBadRequest, "")

	if out := mustControl(t, api, "audio.set", `{"muted":true,"volume":0.5}`); strings.TrimSpace(string(out)) != `{"ok":true}` {
		t.Fatalf("audio.set = %s", out)
	}
	// An omitted params object is an empty update, not an error.
	if out := mustControl(t, api, "audio.set", nil); strings.TrimSpace(string(out)) != `{"ok":true}` {
		t.Fatalf("audio.set nil = %s", out)
	}
}

func TestControlStateJSONKeysCoverDiagnosticsPendingListAndNestedTypes(t *testing.T) {
	top, nested := APIStateJSONKeys()
	has := func(keys []string, want string) bool {
		for _, k := range keys {
			if k == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{
		"status", "pendingSender", "pendingSenders", "audioDevice",
		"audioMaxInFlight", "audioDeviceErrors", "audioDeviceReopens",
		"audioDataRx", "audioControlRx", "audioPeerDrops", "audioShortDrops",
		"audioSourceDrops", "audioControlRtpDrops", "nowPlaying", "android", "recording",
	} {
		if !has(top, want) {
			t.Errorf("APIStateJSONKeys() top missing %q", want)
		}
	}
	for _, nestedField := range []string{"pendingSender", "pendingSenders", "nowPlaying", "android", "recording"} {
		if len(nested[nestedField]) == 0 {
			t.Errorf("APIStateJSONKeys() nested keys missing for %q", nestedField)
		}
	}
	for _, key := range []string{"fingerprint", "remote", "ageSeconds", "label", "model"} {
		if !has(nested["pendingSender"], key) {
			t.Errorf("pendingSender nested keys missing %q: %v", key, nested["pendingSender"])
		}
	}
}

// TestControlAPIOverStdio drives the real controlAPI through a real
// airplayrpc Server and Client over pipes, exactly as the receiver child and
// UI talk: state, binary artwork (base64), concurrent requests, coded errors,
// server events and stdin-EOF shutdown of Serve.
func TestControlAPIOverStdio(t *testing.T) {
	pic := []byte("\xff\xd8\xff\xe0jpegbytes")
	api := newTestAPIHandler(&trustResetControl{artwork: pic, artworkType: "image/jpeg"})
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	srv := airplayrpc.NewServer(c2sR, s2cW, api.Handle)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	events := make(chan string, 4)
	client := airplayrpc.NewClient(c2sW, s2cR, func(event string, data json.RawMessage) {
		events <- event
	})
	t.Cleanup(func() {
		client.Close()
		cancel()
		_ = c2sW.Close()
		_ = c2sR.Close()
		_ = s2cW.Close()
		_ = s2cR.Close()
	})

	if err := srv.Emit("ffmpeg_setup", map[string]any{"message": "準備中"}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	select {
	case ev := <-events:
		if ev != "ffmpeg_setup" {
			t.Fatalf("event = %q", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event not delivered")
	}

	var st apiState
	if err := client.Call(ctx, "state", nil, &st); err != nil {
		t.Fatalf("state: %v", err)
	}
	if st.Name != "鏡屏" || st.Port != 7000 {
		t.Fatalf("state = %+v", st)
	}

	var art struct {
		Data string `json:"data"`
		Mime string `json:"mime"`
	}
	if err := client.Call(ctx, "artwork", nil, &art); err != nil {
		t.Fatalf("artwork: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(art.Data)
	if err != nil || !bytes.Equal(decoded, pic) || art.Mime != "image/jpeg" {
		t.Fatalf("artwork = %q %q (%v)", decoded, art.Mime, err)
	}

	// Concurrent requests on one connection.
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var s apiState
			if err := client.Call(ctx, "state", nil, &s); err != nil {
				errs <- err
				return
			}
			if s.Name != "鏡屏" {
				errs <- errors.New("bad state name")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent call: %v", err)
	}

	var rpcErr *airplayrpc.Error
	err = client.Call(ctx, "no.such", nil, nil)
	if !errors.As(err, &rpcErr) || rpcErr.Code != airplayrpc.CodeMethodNotFound {
		t.Fatalf("unknown method err = %v", err)
	}

	// Closing the UI's write end (stdin) ends Serve.
	_ = c2sW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit on stdin EOF")
	}
}
