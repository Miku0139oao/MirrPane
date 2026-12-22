//go:build windows

package main

import (
	"image"
	"sync"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/framefeed"
)

// feedFrameSource reads the pictures the sidecar publishes into the named
// shared-memory section and hands the newest one to the UI without copying.
// The section only exists once airplayd runs, so opening it is retried until
// it appears.
//
// The sidecar publishes NV12 planes, which the video surface shows through
// ui.Bitmap.UpdateYUV (the GPU converts them while sampling); RGBA pictures
// are still accepted from a producer that has only those.
//
// Lifetime: the picture Latest or LatestNV12 returns stays backed by its
// claimed slot until a later call adopts a different picture, which releases
// that slot in the same call that returns the replacement, or until Close. A
// sidecar restart that reuses the section does not release the slot
// (framefeed keeps it), so the picture on screen is never invalidated or
// re-uploaded for the same frame.
type feedFrameSource struct {
	mapping string

	mu          sync.Mutex
	reader      *framefeed.Reader
	lastAttempt time.Time
	lastSeq     uint64
	haveSeq     bool
	// dead is set when the section's layout changed incompatibly. The mapping
	// stays alive so the last picture remains readable; no new pictures come.
	dead bool
	// closed is set by Close, so a build that still runs after shutdown cannot
	// map the section again and start handing out pictures nobody will close.
	closed bool
	// img and nv describe the slot held by reader. They are reused so
	// presenting a frame allocates nothing; the pixels stay the slot's.
	img image.RGBA
	nv  NV12Frame
}

// newPlatformFrameSource returns the real shared-memory frame source.
func newPlatformFrameSource(mapping string) FrameSource {
	if mapping == "" {
		mapping = framefeed.DefaultMappingName
	}
	return &feedFrameSource{mapping: mapping}
}

// nextFrame returns the newest published picture when its format is the one
// asked for, and marks it adopted. A picture in another format is left
// unadopted so the matching call can take it.
func (s *feedFrameSource) nextFrame(format uint32) (framefeed.Frame, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.dead {
		return framefeed.Frame{}, false
	}
	if s.reader == nil {
		if time.Since(s.lastAttempt) < 500*time.Millisecond {
			return framefeed.Frame{}, false
		}
		s.lastAttempt = time.Now()
		r, err := framefeed.Open(s.mapping)
		if err != nil {
			return framefeed.Frame{}, false
		}
		s.reader = r
		s.haveSeq = false
	}
	f, ok := s.reader.Latest()
	if !ok {
		if s.reader.Stale() {
			s.dead = true
		}
		return framefeed.Frame{}, false
	}
	if s.haveSeq && f.Seq == s.lastSeq {
		return framefeed.Frame{}, false
	}
	if f.Format != format {
		return framefeed.Frame{}, false
	}
	s.lastSeq, s.haveSeq = f.Seq, true
	return f, true
}

// Latest returns only newly published RGBA pictures. When the producer has
// not published a newer picture it reports false, so the UI skips the GPU
// upload entirely instead of re-uploading an unchanged frame.
func (s *feedFrameSource) Latest() (*image.RGBA, bool) {
	f, ok := s.nextFrame(framefeed.FormatRGBA)
	if !ok {
		return nil, false
	}
	s.img = image.RGBA{
		Pix:    f.Pixels,
		Stride: f.Stride,
		Rect:   image.Rect(0, 0, f.Width, f.Height),
	}
	return &s.img, true
}

// LatestNV12 returns only newly published NV12 pictures, the sidecar's
// normal format.
func (s *feedFrameSource) LatestNV12() (*NV12Frame, bool) {
	f, ok := s.nextFrame(framefeed.FormatNV12)
	if !ok {
		return nil, false
	}
	s.nv = NV12Frame{
		Width:    f.Width,
		Height:   f.Height,
		Y:        f.Pixels,
		UV:       f.UV,
		YStride:  f.Stride,
		UVStride: f.Stride,
		Color:    f.Color,
		Seq:      f.Seq,
	}
	return &s.nv, true
}

// Close releases the mapped section and any held slot.
func (s *feedFrameSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.haveSeq = false
	if s.reader == nil {
		return nil
	}
	err := s.reader.Close()
	s.reader = nil
	return err
}
