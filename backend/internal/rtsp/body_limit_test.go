package rtsp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestEndpointBodyLimit(t *testing.T) {
	cases := []struct {
		req  Request
		want int
	}{
		{Request{Method: "SET_PARAMETER", Target: "/x"}, maxBodyBytes},
		{Request{Method: "SETUP", Target: "rtsp://192.168.1.20/1"}, maxSetupBodyBytes},
		{Request{Method: "POST", Target: "/setup"}, maxSetupBodyBytes},
		{Request{Method: "POST", Target: "/feedback"}, maxFeedbackBodyBytes},
		{Request{Method: "POST", Target: "/pair-setup"}, maxSmallBodyBytes},
		{Request{Method: "POST", Target: "/pair-verify?x=1"}, maxSmallBodyBytes},
		{Request{Method: "POST", Target: "/fp-setup"}, maxSmallBodyBytes},
		{Request{Method: "GET", Target: "/info"}, maxSmallBodyBytes},
		{Request{Method: "POST", Target: "/unknown"}, maxSmallBodyBytes},
	}
	for _, tc := range cases {
		req := tc.req
		if got := endpointBodyLimit(&req); got != tc.want {
			t.Errorf("%s %s limit = %d, want %d", req.Method, req.Target, got, tc.want)
		}
	}
	// The setup cap must comfortably hold a real /setup plist (a few KiB); the
	// small cap must stay small enough that a malformed request cannot reserve
	// megabytes before being refused.
	if maxSetupBodyBytes < 16<<10 || maxSmallBodyBytes > 16<<10 || maxBodyBytes != 4<<20 {
		t.Fatalf("caps look wrong: setup=%d small=%d dmap=%d", maxSetupBodyBytes, maxSmallBodyBytes, maxBodyBytes)
	}
}

func TestReadRequestEnforcesEndpointBodyCapBeforeAllocating(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"setup plist", "POST /setup RTSP/1.0\r\nContent-Length: 65537\r\n\r\n"},
		{"rtsp setup", fmt.Sprintf("SETUP /1 RTSP/1.0\r\nContent-Length: %d\r\n\r\n", maxSetupBodyBytes+1)},
		{"feedback", fmt.Sprintf("POST /feedback RTSP/1.0\r\nContent-Length: %d\r\n\r\n", maxFeedbackBodyBytes+1)},
		{"pairing", fmt.Sprintf("POST /pair-setup RTSP/1.0\r\nContent-Length: %d\r\n\r\n", maxSmallBodyBytes+1)},
		{"info", fmt.Sprintf("GET /info RTSP/1.0\r\nContent-Length: %d\r\n\r\n", maxSmallBodyBytes+1)},
		{"unknown path", fmt.Sprintf("POST /x RTSP/1.0\r\nContent-Length: %d\r\n\r\n", maxSmallBodyBytes+1)},
		// A huge declaration must be rejected from the header alone; a regression
		// that allocates first would try to reserve a gigabyte here.
		{"huge declaration", "POST /pair-setup RTSP/1.0\r\nContent-Length: 1073741824\r\n\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readRequest(bufio.NewReader(strings.NewReader(tc.raw)))
			if !errors.Is(err, errBodyTooLarge) || !errors.Is(err, errBadRequest) {
				t.Fatalf("error = %v, want errBodyTooLarge wrapping errBadRequest", err)
			}
		})
	}

	// SET_PARAMETER keeps the full cap for cover art: 1 MiB is accepted (and
	// then fails on the missing body rather than on the limit).
	_, err := readRequest(bufio.NewReader(strings.NewReader("SET_PARAMETER /x RTSP/1.0\r\nContent-Length: 1048576\r\n\r\n")))
	if errors.Is(err, errBodyTooLarge) || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
		t.Fatalf("SET_PARAMETER error = %v, want body-limit to accept and the read to end short", err)
	}
	// A small pairing body is accepted in full.
	req, err := readRequest(bufio.NewReader(strings.NewReader("POST /pair-setup RTSP/1.0\r\nContent-Length: 3\r\n\r\nabc")))
	if err != nil || string(req.Body) != "abc" {
		t.Fatalf("small body = %q, %v", req.Body, err)
	}
}
