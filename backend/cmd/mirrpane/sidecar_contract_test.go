package main

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayd"
)

// JSON keys are parsed exactly like state.go's helper so the two packages can
// be compared without sharing a type.
func jsonKeysOf(t reflect.Type) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	keys := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		switch name {
		case "-":
			continue
		case "":
			name = field.Name
		}
		keys = append(keys, name)
	}
	return keys
}

// The sidecar decodes the state method result into ReceiverState. If airplayd adds a JSON
// key without adding it here, the UI silently loses data; this test fails as
// soon as the two contracts diverge.
func TestReceiverStateMatchesAPIStateContract(t *testing.T) {
	receiverKeys, receiverNested := airplayd.APIStateJSONKeys()
	sidecarKeys := jsonKeysOf(reflect.TypeOf(ReceiverState{}))

	for _, key := range receiverKeys {
		if !slices.Contains(sidecarKeys, key) {
			t.Errorf("airplayd apiState emits %q but sidecar ReceiverState has no such field", key)
		}
	}
	for _, key := range sidecarKeys {
		if !slices.Contains(receiverKeys, key) {
			t.Errorf("sidecar ReceiverState field %q is not emitted by airplayd apiState", key)
		}
	}
	if len(receiverKeys) == 0 || len(sidecarKeys) == 0 {
		t.Fatal("contract reflection returned no keys")
	}

	sidecarNested := map[string]reflect.Type{
		"pendingSender":  reflect.TypeOf(PendingSender{}),
		"pendingSenders": reflect.TypeOf(PendingSender{}),
		"nowPlaying":     reflect.TypeOf(NowPlayingState{}),
		"android":        reflect.TypeOf(AndroidState{}),
		"recording":      reflect.TypeOf(RecordingState{}),
	}
	for name, want := range receiverNested {
		typ, ok := sidecarNested[name]
		if !ok {
			t.Errorf("airplayd apiState nested field %q has no sidecar counterpart", name)
			continue
		}
		got := jsonKeysOf(typ)
		for _, key := range want {
			if !slices.Contains(got, key) {
				t.Errorf("airplayd %s emits %q but the sidecar type has no such field", name, key)
			}
		}
		for _, key := range got {
			if !slices.Contains(want, key) {
				t.Errorf("sidecar %s field %q is not emitted by airplayd", name, key)
			}
		}
	}
	for name := range sidecarNested {
		if _, ok := receiverNested[name]; !ok {
			t.Errorf("sidecar nested type %q is not emitted by airplayd apiState", name)
		}
	}
}

// The missing audio diagnostics and the multi-sender approval list decode from
// the receiver's JSON spelling.
func TestReceiverStateDecodesAudioDiagnosticsAndPendingSenders(t *testing.T) {
	var st ReceiverState
	body := `{
		"status":"idle",
		"pendingSender":{"fingerprint":"sha256:aa","remote":"192.168.1.20","ageSeconds":3,"label":"iPhone","model":"iPhone18,2"},
		"pendingSenders":[
			{"fingerprint":"sha256:aa","remote":"192.168.1.20","ageSeconds":3,"label":"iPhone","model":"iPhone18,2"},
			{"fingerprint":"sha256:bb","remote":"192.168.1.21","ageSeconds":9}
		],
		"audioDevice":"Speakers",
		"audioMaxInFlight":7,
		"audioDeviceErrors":1,
		"audioDeviceReopens":2,
		"audioDataRx":100,
		"audioControlRx":50,
		"audioPeerDrops":4,
		"audioShortDrops":3,
		"audioSourceDrops":2,
		"audioControlRtpDrops":1
	}`
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if st.PendingSender == nil || st.PendingSender.Model != "iPhone18,2" || len(st.PendingSenders) != 2 ||
		st.PendingSenders[1].Fingerprint != "sha256:bb" {
		t.Fatalf("pending senders = %+v / %+v", st.PendingSender, st.PendingSenders)
	}
	if st.AudioDevice != "Speakers" || st.AudioMaxInFlight != 7 || st.AudioDeviceErrors != 1 ||
		st.AudioDeviceReopens != 2 || st.AudioDataRx != 100 || st.AudioControlRx != 50 ||
		st.AudioPeerDrops != 4 || st.AudioShortDrops != 3 || st.AudioSourceDrops != 2 ||
		st.AudioControlRTPDrops != 1 {
		t.Fatalf("audio diagnostics = %+v", st)
	}
}
