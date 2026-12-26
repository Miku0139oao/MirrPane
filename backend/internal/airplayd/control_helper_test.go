package airplayd

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
)

// controlCall invokes one control method in-process and returns the JSON of
// its result, mirroring the encode/decode the stdio transport performs. params
// may be nil, a JSON string or json.RawMessage (sent as-is), or a Go value.
func controlCall(t *testing.T, api *controlAPI, method string, params any) (json.RawMessage, error) {
	t.Helper()
	var raw json.RawMessage
	switch p := params.(type) {
	case nil:
	case string:
		raw = json.RawMessage(p)
	case json.RawMessage:
		raw = p
	default:
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("controlCall marshal params: %v", err)
		}
		raw = b
	}
	res, err := api.Handle(context.Background(), method, raw)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("controlCall marshal result: %v", err)
	}
	return body, nil
}

// mustControl invokes one control method and fails the test on error.
func mustControl(t *testing.T, api *controlAPI, method string, params any) json.RawMessage {
	t.Helper()
	body, err := controlCall(t, api, method, params)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return body
}

// controlCode reports the RPC error code of err ("" when err is nil or not a
// coded control error).
func controlCode(err error) string {
	var rpcErr *airplayrpc.Error
	if errors.As(err, &rpcErr) {
		return rpcErr.Code
	}
	return ""
}

// wantControlError fails the test unless err is a coded control error with
// the given code and a message containing wantMsg (when non-empty).
func wantControlError(t *testing.T, err error, code, wantMsg string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s error %q, got nil", code, wantMsg)
	}
	if got := controlCode(err); got != code {
		t.Fatalf("error code = %q (%v), want %q", got, err, code)
	}
	if wantMsg != "" && !strings.Contains(err.Error(), wantMsg) {
		t.Fatalf("error %q does not contain %q", err.Error(), wantMsg)
	}
}
