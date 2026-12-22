package airplayd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

func avccSample(nals ...[]byte) []byte {
	var out []byte
	for _, n := range nals {
		out = binary.BigEndian.AppendUint32(out, uint32(len(n)))
		out = append(out, n...)
	}
	return out
}

// cannedLiveFLV builds the tag sequence the live output sends a new
// subscriber: metadata, AVC sequence header, a keyframe, an inter frame,
// AAC sequence header and audio frames.
func cannedLiveFLV() []byte {
	avcC := []byte{1, 0x42, 0x00, 0x1E, 0xFF, 0xE1, 0, 4, 0x67, 0x42, 0x00, 0x1E, 1, 0, 2, 0x68, 0xCE}
	asc := []byte{0x11, 0x90}
	var b []byte
	b = append(b, record.FLVFileHeader(true, true)...)
	b = append(b, record.FLVMetadataTag(record.FLVMetadata{Width: 1280, Height: 720, HasVideo: true, HasAudio: true, AudioSampleRate: 48000, AudioChannels: 2})...)
	b = append(b, record.FLVVideoConfigTag(0, avcC)...)
	b = append(b, record.FLVVideoTag(0, true, avccSample([]byte{0x65, 0x88, 0x84, 0x21}), 0)...)
	b = append(b, record.FLVAudioConfigTag(0, asc)...)
	b = append(b, record.FLVVideoTag(33, false, avccSample([]byte{0x41, 0x9A, 0x22}), 0)...)
	b = append(b, record.FLVAudioTag(23, []byte{0x21, 0x10, 0x04, 0x60})...)
	b = append(b, record.FLVVideoTag(66, false, avccSample([]byte{0x41, 0x9B, 0x23}), 0)...)
	b = append(b, record.FLVVideoTag(99, false, avccSample([]byte{0x41, 0x9C, 0x24}), 0)...)
	b = append(b, record.FLVAudioTag(69, []byte{0x21, 0x10, 0x04, 0x61})...)
	return b
}

// tsPID walks a transport stream and reports each packet's PID and payload
// start, verifying framing on the way.
func tsPackets(t *testing.T, data []byte) []struct {
	pid     uint16
	pusi    bool
	payload []byte
} {
	t.Helper()
	if len(data) == 0 || len(data)%188 != 0 {
		t.Fatalf("transport stream length %d is not a positive multiple of 188", len(data))
	}
	var out []struct {
		pid     uint16
		pusi    bool
		payload []byte
	}
	for off := 0; off < len(data); off += 188 {
		pkt := data[off : off+188]
		if pkt[0] != 0x47 {
			t.Fatalf("TS packet at %d has sync byte %#x", off, pkt[0])
		}
		afc := (pkt[3] >> 4) & 0x03
		pos := 4
		if afc == 3 {
			pos = 5 + int(pkt[4])
		}
		out = append(out, struct {
			pid     uint16
			pusi    bool
			payload []byte
		}{
			pid:     uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2]),
			pusi:    pkt[1]&0x40 != 0,
			payload: pkt[pos:],
		})
	}
	return out
}

func TestSRTRelayRemuxesFLVToMPEGTS(t *testing.T) {
	o := newSRTOutput(nil, nil)
	var buf bytes.Buffer
	err := o.relay(&buf, bytes.NewReader(cannedLiveFLV()))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("relay error = %v, want io.EOF at the end of the canned stream", err)
	}
	pkts := tsPackets(t, buf.Bytes())

	var pat, pmt int
	var videoPES, audioPES []byte
	for _, p := range pkts {
		switch p.pid {
		case 0x0000:
			pat++
		case 0x1000:
			pmt++
		case 0x0100:
			if p.pusi && videoPES == nil {
				videoPES = append([]byte(nil), p.payload...)
			}
		case 0x0101:
			if p.pusi && audioPES == nil {
				audioPES = append([]byte(nil), p.payload...)
			}
		}
	}
	if pat == 0 || pmt == 0 {
		t.Fatalf("stream carries PAT %d times and PMT %d times, want both", pat, pmt)
	}
	if !bytes.HasPrefix(videoPES, []byte{0, 0, 1, 0xE0}) {
		t.Fatalf("first video PES starts with % x, want a video PES header", videoPES[:min(len(videoPES), 6)])
	}
	// The first video access unit carries the AUD, SPS (0x67), PPS (0x68) and
	// IDR (0x65) NAL units as Annex-B with four-byte start codes.
	for _, nal := range [][]byte{{0, 0, 0, 1, 0x09, 0xF0}, {0, 0, 0, 1, 0x67, 0x42}, {0, 0, 0, 1, 0x68, 0xCE}, {0, 0, 0, 1, 0x65, 0x88}} {
		if !bytes.Contains(videoPES, nal) {
			t.Fatalf("video PES lacks NAL % x: % x", nal, videoPES)
		}
	}
	if !bytes.HasPrefix(audioPES, []byte{0, 0, 1, 0xC0}) {
		t.Fatalf("first audio PES starts with % x, want an audio PES header", audioPES[:min(len(audioPES), 6)])
	}
	if !bytes.Contains(audioPES, []byte{0xFF, 0xF1}) {
		t.Fatalf("audio PES lacks an ADTS header: % x", audioPES)
	}
}

func TestSRTListenerStreamsToCaller(t *testing.T) {
	flv := cannedLiveFLV()
	queries := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case queries <- r.URL.RawQuery:
		default:
		}
		w.Header().Set("Content-Type", "video/x-flv")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write(flv[:13])
		if flusher != nil {
			flusher.Flush()
		}
		rest := flv[13:]
		for len(rest) > 0 {
			n := min(len(rest), 96)
			if _, err := w.Write(rest[:n]); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			rest = rest[n:]
			time.Sleep(2 * time.Millisecond)
		}
		// Keep the source open past the SRT latency so the caller receives
		// the packets before the stream ends, as a real live session does.
		select {
		case <-r.Context().Done():
		case <-time.After(800 * time.Millisecond):
		}
	}))
	defer srv.Close()

	o := newSRTOutput(nil, func() string { return srv.URL })
	port, err := o.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer o.Close()
	if port <= 0 {
		t.Fatalf("bound port = %d", port)
	}

	conn, err := srt.Dial("srt", fmt.Sprintf("127.0.0.1:%d", port), srt.DefaultConfig())
	if err != nil {
		t.Fatalf("srt.Dial: %v", err)
	}
	defer conn.Close()

	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		var got []byte
		buf := make([]byte, 2048)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				got = append(got, buf[:n]...)
			}
			if err != nil {
				done <- result{got, err}
				return
			}
		}
	}()
	select {
	case res := <-done:
		if len(res.data) == 0 {
			t.Fatalf("SRT caller received no data (err %v)", res.err)
		}
		if len(res.data)%188 != 0 || res.data[0] != 0x47 {
			t.Fatalf("SRT payload is not transport stream packets: %d bytes, first %#x", len(res.data), res.data[0])
		}
		// Every 1316-byte chunk is seven TS packets; the whole stream must
		// parse as TS.
		tsPackets(t, res.data)
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the SRT stream")
	}
	// The relay tags its connection to the live stream as the SRT consumer so
	// the live output does not count it as an OBS client.
	select {
	case q := <-queries:
		if q != "consumer=srt" {
			t.Fatalf("relay request query = %q, want consumer=srt", q)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the SRT relay never opened the live stream")
	}

	// The output reports the caller while connected and none after Stop.
	o.Stop()
	if p, clients, _ := o.Status(); p != 0 || clients != 0 {
		t.Fatalf("after Stop: port=%d clients=%d, want 0/0", p, clients)
	}
}

func TestSRTStartTwiceAndStop(t *testing.T) {
	o := newSRTOutput(nil, func() string { return "" })
	p1, err := o.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	p2, err := o.Start(0)
	if err != nil || p2 != p1 {
		t.Fatalf("second Start = %d, %v; want the running port %d", p2, err, p1)
	}
	if port, clients, errMsg := o.Status(); port != p1 || clients != 0 || errMsg != "" {
		t.Fatalf("Status = %d, %d, %q", port, clients, errMsg)
	}
	o.Stop()
	if port, _, _ := o.Status(); port != 0 {
		t.Fatalf("port after Stop = %d, want 0", port)
	}
	o.Close()
	if _, err := o.Start(0); err == nil {
		t.Fatal("Start after Close succeeded")
	}
}

func TestSRTStartReportsTakenExplicitPort(t *testing.T) {
	first := newSRTOutput(nil, func() string { return "" })
	port, err := first.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer first.Close()
	second := newSRTOutput(nil, func() string { return "" })
	if _, err := second.Start(port); err == nil {
		second.Close()
		t.Fatalf("a second listener bound the explicit port %d that is in use", port)
	}
	if _, _, errMsg := second.Status(); errMsg == "" {
		t.Fatal("a failed Start left no error in Status")
	}
}
