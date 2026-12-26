package scrcpy

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
)

// newScrcpyMockADB builds a fake adb binary for Start-based tests and returns a
// client for it along with the files where the fake records the server args
// and every `forward --remove` call (one per line, appended).
func newScrcpyMockADB(t *testing.T, port int) (client *adb.Client, argsFile, removedFile string) {
	t.Helper()
	dir := t.TempDir()
	if os.Getenv(forwardRegistryEnv) == "" {
		t.Setenv(forwardRegistryEnv, filepath.Join(dir, "scrcpy-forwards.json"))
	}
	argsFile = filepath.Join(dir, "args.txt")
	removedFile = filepath.Join(dir, "removed.txt")
	bin := buildMockScrcpyADB(t, dir, port, argsFile, removedFile)
	client, err := adb.New(bin)
	if err != nil {
		t.Fatalf("adb.New: %v", err)
	}
	return client, argsFile, removedFile
}

// startMockServer runs a minimal scrcpy server that accepts the video socket,
// then the audio socket (when withAudio) and the control socket in scrcpy's
// order, sends the dummy byte and the video handshake, and hands the sockets
// to handle. handle runs until it returns, when the sockets are closed.
func startMockServer(t *testing.T, withAudio bool, handle func(vConn, aConn, cConn net.Conn)) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	port := ln.Addr().(*net.TCPAddr).Port

	go func() {
		vConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer vConn.Close()
		if _, err := vConn.Write([]byte{0x00}); err != nil {
			return
		}
		var aConn net.Conn
		if withAudio {
			aConn, err = ln.Accept()
			if err != nil {
				return
			}
			defer aConn.Close()
		}
		cConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer cConn.Close()

		var hs bytes.Buffer
		var name [64]byte
		copy(name[:], "Mock Android Phone")
		hs.Write(name[:])
		var cid [4]byte
		binary.BigEndian.PutUint32(cid[:], codecIDH264)
		hs.Write(cid[:])
		appendSessionPacket(&hs, 1080, 2340, false)
		if _, err := vConn.Write(hs.Bytes()); err != nil {
			return
		}
		handle(vConn, aConn, cConn)
	}()
	return port
}

// writeRawAudioHeader writes the four-byte raw PCM codec id and one audio
// packet with PTS 4321 and eight bytes of payload.
func writeRawAudioHeader(t *testing.T, conn net.Conn) {
	t.Helper()
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], codecIDRaw)
	if _, err := conn.Write(hdr[:]); err != nil {
		return
	}
	var ph [12]byte
	binary.BigEndian.PutUint64(ph[0:8], 4321)
	binary.BigEndian.PutUint32(ph[8:12], 8)
	if _, err := conn.Write(ph[:]); err != nil {
		return
	}
	_, _ = conn.Write([]byte{1, 0, 2, 0, 3, 0, 4, 0})
}

// Start must return as soon as the video handshake is done: a server that
// withholds the audio header cannot block the session from going live. The
// header is then read asynchronously and exposed through AudioWait.
func TestStartReturnsBeforeAudioHeader(t *testing.T) {
	sendAudio := make(chan struct{})
	port := startMockServer(t, true, func(vConn, aConn, cConn net.Conn) {
		defer func() { _ = vConn.Close() }()
		<-sendAudio
		writeRawAudioHeader(t, aConn)
		var buf [1]byte
		_, _ = io.ReadFull(cConn, buf[:]) // hold the session until Close
	})
	client, _, _ := newScrcpyMockADB(t, port)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	sess, err := Start(ctx, client, Options{Serial: "MOCK123", Audio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Start took %v; it must not wait for the audio header", elapsed)
	}
	if info := sess.Info(); info.DeviceName != "Mock Android Phone" || info.Width != 1080 || info.Height != 2340 {
		t.Fatalf("Info = %+v", info)
	}
	if _, ok := sess.AudioInfo(); ok {
		t.Fatal("AudioInfo reported ready before the server sent the header")
	}
	if err := sess.AudioErr(); err != nil {
		t.Fatalf("AudioErr before header = %v, want nil", err)
	}

	type waitResult struct {
		info AudioInfo
		ok   bool
		err  error
	}
	waitDone := make(chan waitResult, 1)
	go func() {
		info, ok, err := sess.AudioWait(ctx)
		waitDone <- waitResult{info, ok, err}
	}()
	select {
	case res := <-waitDone:
		t.Fatalf("AudioWait resolved before the header was sent: %+v", res)
	case <-time.After(100 * time.Millisecond):
	}

	close(sendAudio)
	select {
	case res := <-waitDone:
		if res.err != nil || !res.ok {
			t.Fatalf("AudioWait = (%+v, %v, %v), want ready raw audio", res.info, res.ok, res.err)
		}
		if res.info.Codec != "raw" || res.info.SampleRate != 48000 || res.info.Channels != 2 {
			t.Fatalf("AudioWait info = %+v", res.info)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AudioWait did not resolve after the header was sent")
	}
	if info, ok := sess.AudioInfo(); !ok || info.Codec != "raw" {
		t.Fatalf("AudioInfo after header = (%+v, %v), want raw", info, ok)
	}
	if err := sess.AudioErr(); err != nil {
		t.Fatalf("AudioErr after header = %v, want nil", err)
	}
	pkt, err := sess.ReadAudio(ctx)
	if err != nil || pkt.PTS != 4321 || len(pkt.Data) != 8 {
		t.Fatalf("ReadAudio = (%+v, %v), want PTS 4321 with 8 bytes", pkt, err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// When the audio stream cannot be used (disabled by the device, an unexpected
// codec, or a server that never sends the header) the video session stays
// usable and AudioWait reports the outcome.
func TestStartAudioHeaderFailureKeepsVideoLive(t *testing.T) {
	cases := []struct {
		name       string
		timeout    time.Duration
		sendHeader func(conn net.Conn)
		wantOK     bool
		wantErr    string
	}{
		{
			name: "device disabled audio",
			sendHeader: func(conn net.Conn) {
				_, _ = conn.Write(make([]byte, 4))
			},
			wantOK: false,
		},
		{
			name: "unexpected codec",
			sendHeader: func(conn net.Conn) {
				var b [4]byte
				binary.BigEndian.PutUint32(b[:], codecIDOpus)
				_, _ = conn.Write(b[:])
			},
			wantErr: "unexpected audio codec",
		},
		{
			name:       "header never arrives",
			timeout:    150 * time.Millisecond,
			sendHeader: func(conn net.Conn) {}, // hold the socket open, send nothing
			wantErr:    "audio header",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldTimeout := audioHeaderTimeout
			if tc.timeout > 0 {
				audioHeaderTimeout = tc.timeout
			}
			t.Cleanup(func() { audioHeaderTimeout = oldTimeout })

			port := startMockServer(t, true, func(vConn, aConn, cConn net.Conn) {
				var video bytes.Buffer
				appendVideoPacket(&video, 777, false, true, []byte{0, 0, 0, 1, 0x65, 0x88})
				_, _ = vConn.Write(video.Bytes())
				tc.sendHeader(aConn)
				var buf [1]byte
				_, _ = io.ReadFull(cConn, buf[:]) // hold until Close
			})
			client, _, _ := newScrcpyMockADB(t, port)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			start := time.Now()
			sess, err := Start(ctx, client, Options{Serial: "MOCK123", Audio: true})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("Start took %v", elapsed)
			}

			info, ok, err := sess.AudioWait(ctx)
			if ok != tc.wantOK {
				t.Fatalf("AudioWait ok = %v, want %v (info %+v, err %v)", ok, tc.wantOK, info, err)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("AudioWait err = %v, want nil", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("AudioWait err = %v, want it to mention %q", err, tc.wantErr)
			}
			if tc.timeout > 0 {
				if aerr := sess.AudioErr(); aerr == nil {
					t.Fatal("AudioErr did not report the header timeout")
				}
			}

			// Video keeps working regardless of the audio outcome.
			pkt, err := sess.ReadVideo(ctx)
			if err != nil || !pkt.Keyframe || pkt.PTS != 777 {
				t.Fatalf("ReadVideo after audio failure = (%+v, %v)", pkt, err)
			}
			if err := sess.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

// Closing a session whose audio header is still pending must unblock the
// background header read promptly (cancellation), and AudioWait then reports
// the closed session instead of hanging.
func TestCloseCancelsPendingAudioHeader(t *testing.T) {
	port := startMockServer(t, true, func(vConn, aConn, cConn net.Conn) {
		// Never send the audio header; hold everything until the client closes.
		var buf [1]byte
		_, _ = io.ReadFull(cConn, buf[:])
	})
	client, _, _ := newScrcpyMockADB(t, port)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := Start(ctx, client, Options{Serial: "MOCK123", Audio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// A short AudioWait still waits while the session is open.
	shortCtx, shortCancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer shortCancel()
	if _, _, err := sess.AudioWait(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AudioWait with pending header = %v, want DeadlineExceeded", err)
	}

	start := time.Now()
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Close took %v with a pending audio header, want prompt cancellation", elapsed)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()
	if _, ok, err := sess.AudioWait(waitCtx); ok || !errors.Is(err, io.EOF) {
		t.Fatalf("AudioWait after Close = (ok %v, err %v), want io.EOF", ok, err)
	}
	if _, ok := sess.AudioInfo(); ok {
		t.Fatal("AudioInfo reported ready after Close")
	}
}

// A session built without audio resolves AudioWait at once as unavailable.
func TestAudioWaitWithoutAudio(t *testing.T) {
	vClient, vServer := net.Pipe()
	cClient, cServer := net.Pipe()
	defer vServer.Close()
	defer cServer.Close()
	sess := NewSessionWithConns(vClient, cClient, Info{})
	defer sess.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if info, ok, err := sess.AudioWait(ctx); ok || err != nil || info != (AudioInfo{}) {
		t.Fatalf("AudioWait without audio = (%+v, %v, %v), want zero, false, nil", info, ok, err)
	}
}

// Start passes normalized quality settings to the server.
func TestStartClampsQualityOptions(t *testing.T) {
	port := startMockServer(t, false, func(vConn, aConn, cConn net.Conn) {
		var buf [1]byte
		_, _ = io.ReadFull(cConn, buf[:])
	})
	client, argsFile, _ := newScrcpyMockADB(t, port)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := Start(ctx, client, Options{Serial: "MOCK123", MaxSize: 99999, MaxFPS: 1000, BitRate: 1 << 40})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	// The fake adb shell writes the args file after the process starts, which
	// can race the handshake served by the mock server.
	var rawArgs []byte
	deadline := time.Now().Add(3 * time.Second)
	for {
		rawArgs, err = os.ReadFile(argsFile)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("read server args: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	argsStr := string(rawArgs)
	for _, want := range []string{"max_size=4096", "max_fps=120", "video_bit_rate=50000000"} {
		if !strings.Contains(argsStr, want) {
			t.Errorf("server args missing clamped %q in:\n%s", want, argsStr)
		}
	}
}
