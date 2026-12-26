package airplayd

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/trust"
)

func TestControlStateIncludesPendingSenderOrNull(t *testing.T) {
	fingerprint := trust.Fingerprint([]byte("sender"))
	for _, control := range []receiverControl{nil, &trustResetControl{}, &trustResetControl{
		pending: []receiver.PendingSender{{Fingerprint: fingerprint, Remote: "2001:db8::20", AgeSeconds: 42}},
	}} {
		raw := mustControl(t, newTestAPIHandler(control), "state", nil)
		var body map[string]json.RawMessage
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("state decode: %v (%s)", err, raw)
		}
		pending, exists := body["pendingSender"]
		if !exists || body["name"] == nil || body["port"] == nil || body["videoFrames"] == nil || body["audioBuffer"] == nil {
			t.Fatal("pendingSender or existing state keys disappeared")
		}
		if control == nil || len(control.PendingSenders()) == 0 {
			if string(pending) != "null" {
				t.Fatalf("empty pendingSender = %s, want null", pending)
			}
			continue
		}
		var sender receiver.PendingSender
		if err := json.Unmarshal(pending, &sender); err != nil || sender.Fingerprint != fingerprint || sender.Remote != "2001:db8::20" || sender.AgeSeconds != 42 {
			t.Fatalf("pendingSender = %s, %v", pending, err)
		}
	}
}

func TestApprovalAndRejectionMethods(t *testing.T) {
	fingerprint := trust.Fingerprint([]byte("sender"))
	body := `{"fingerprint":"` + fingerprint + `"}`
	for _, action := range []string{"approve", "reject", "reset"} {
		t.Run(action, func(t *testing.T) {
			control := &trustResetControl{pending: []receiver.PendingSender{{Fingerprint: fingerprint, Remote: "192.168.1.20"}}}
			api := newTestAPIHandler(control)
			var params any = body
			if action == "reset" {
				params = nil
			}
			out := mustControl(t, api, "trust."+action, params)
			if strings.TrimSpace(string(out)) != `{"ok":true}` {
				t.Fatalf("%s = %s", action, out)
			}
			if len(control.pending) != 0 || (action == "approve" && len(control.approved) != 1) ||
				(action == "reject" && len(control.rejected) != 1) || (action == "reset" && control.resets != 1) {
				t.Fatal("approval method did not call the matching receiver action")
			}
			state := mustControl(t, api, "state", nil)
			if !strings.Contains(string(state), `"pendingSender":null`) {
				t.Fatal("resolved approval remained visible in state")
			}
		})
	}
	control := &trustResetControl{}
	api := newTestAPIHandler(control)
	_, err := controlCall(t, api, "trust.approve", body)
	wantControlError(t, err, airplayrpc.CodeNotFound, "")
	for range 2 {
		if _, err := controlCall(t, api, "trust.reject", body); err != nil {
			t.Fatalf("idempotent reject: %v", err)
		}
	}
}

func TestApprovalMethodBadInputAndPersistenceErrors(t *testing.T) {
	fingerprint := trust.Fingerprint([]byte("sender"))
	validBody := `{"fingerprint":"` + fingerprint + `"}`
	for _, action := range []string{"approve", "reject"} {
		for _, body := range []string{"", "null", "[]", "{}", `{"fingerprint":1}`, `{"fingerprint":"bad"}`,
			validBody + `{}`, strings.TrimSuffix(validBody, "}") + `,"extra":true}`, `{"fingerprint":"` + strings.Repeat("a", 2000) + `"}`} {
			control := &trustResetControl{}
			_, err := controlCall(t, newTestAPIHandler(control), "trust."+action, body)
			if controlCode(err) != airplayrpc.CodeBadRequest || len(control.approved)+len(control.rejected) != 0 {
				t.Fatalf("%s bad params %q = %v", action, body, err)
			}
		}
		for _, control := range []receiverControl{nil, &trustResetControl{
			approvalErr: errors.New("storage unavailable"), rejectionErr: errors.New("storage unavailable"),
		}} {
			_, err := controlCall(t, newTestAPIHandler(control), "trust."+action, validBody)
			if control == nil {
				wantControlError(t, err, airplayrpc.CodeUnavailable, "receiver unavailable")
			} else {
				wantControlError(t, err, airplayrpc.CodeInternal, "storage unavailable")
			}
		}
	}
}
