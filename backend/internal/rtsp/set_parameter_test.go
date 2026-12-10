package rtsp

import "testing"

// SET_PARAMETER bodies the control server does not interpret itself must reach
// the protocol layer with their content type; that is where the sender's track
// metadata (application/x-dmap-tagged) is parsed.
func TestSetParameterForwardsUninterpretedBodies(t *testing.T) {
	s := newTestServer()
	type seen struct {
		remote, contentType string
		body                []byte
	}
	var got []seen
	s.OnSetParameter = func(remote, contentType string, body []byte) {
		got = append(got, seen{remote, contentType, append([]byte(nil), body...)})
	}

	dmap := []byte{'m', 'l', 'i', 't', 0, 0, 0, 8, 'm', 'i', 'n', 'm', 0, 0, 0, 0}
	resp := s.dispatch(&Request{
		Method:   "SET_PARAMETER",
		Target:   "rtsp://192.168.1.20/1",
		Protocol: "RTSP/1.0",
		Headers:  map[string]string{"content-type": "application/x-dmap-tagged"},
		Body:     dmap,
	}, "192.168.1.77")
	if resp.status() != 200 {
		t.Fatalf("SET_PARAMETER returned %d", resp.status())
	}
	if len(got) != 1 || got[0].contentType != "application/x-dmap-tagged" ||
		got[0].remote != "192.168.1.77" || string(got[0].body) != string(dmap) {
		t.Fatalf("forwarded %+v", got)
	}

	// Volume updates are the control server's own and must not be forwarded.
	resp = s.dispatch(&Request{
		Method:   "SET_PARAMETER",
		Target:   "rtsp://192.168.1.20/1",
		Protocol: "RTSP/1.0",
		Headers:  map[string]string{"content-type": "text/parameters"},
		Body:     []byte("volume: -12.0\r\n"),
	}, "192.168.1.77")
	if resp.status() != 200 || len(got) != 1 {
		t.Fatalf("volume update forwarded (status %d, %d forwarded)", resp.status(), len(got))
	}
}
