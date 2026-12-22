package record

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// FLV tag types, as the live FLV writer emits them.
const (
	FLVTagAudio  = 8
	FLVTagVideo  = 9
	FLVTagScript = 18
)

// FLVTag is one tag of a live FLV stream.
type FLVTag struct {
	Type      byte
	Timestamp uint32 // milliseconds, as the 24-bit timestamp plus extension byte
	Data      []byte
}

// FLVReader reads a live FLV stream tag by tag, the inverse of the writers in
// flv.go. It is used to remux the loopback live output into other containers
// (the SRT output's MPEG-TS).
type FLVReader struct {
	r      io.Reader
	header [11]byte
	prev   [4]byte // PreviousTagSize of the last tag
	buf    []byte  // reused tag data for NextInto
}

// NewFLVReader consumes and validates the FLV file header and the initial
// PreviousTagSize0, leaving the reader at the first tag.
func NewFLVReader(r io.Reader) (*FLVReader, error) {
	var head [9]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, fmt.Errorf("record: read FLV header: %w", err)
	}
	if string(head[:3]) != "FLV" {
		return nil, errors.New("record: not an FLV stream")
	}
	offset := int(binary.BigEndian.Uint32(head[5:9]))
	if offset < 9 || offset > 1<<16 {
		return nil, fmt.Errorf("record: invalid FLV header size %d", offset)
	}
	if offset > 9 {
		if _, err := io.CopyN(io.Discard, r, int64(offset-9)); err != nil {
			return nil, fmt.Errorf("record: read FLV header: %w", err)
		}
	}
	var prev [4]byte
	if _, err := io.ReadFull(r, prev[:]); err != nil {
		return nil, fmt.Errorf("record: read FLV PreviousTagSize0: %w", err)
	}
	return &FLVReader{r: r}, nil
}

// Next reads the next tag into a freshly allocated slice that the caller
// owns. io.EOF (or io.ErrUnexpectedEOF when the stream stops mid-tag) ends
// the stream.
func (r *FLVReader) Next() (FLVTag, error) {
	var tag FLVTag
	if err := r.NextInto(&tag); err != nil {
		return FLVTag{}, err
	}
	data := make([]byte, len(tag.Data))
	copy(data, tag.Data)
	tag.Data = data
	return tag, nil
}

// NextInto reads the next tag into tag, reusing the reader's buffer for the
// tag data: tag.Data stays valid only until the next call. It is the
// allocation-free form of Next for consumers that process each tag as they
// read it. The error behaviour matches Next.
func (r *FLVReader) NextInto(tag *FLVTag) error {
	if _, err := io.ReadFull(r.r, r.header[:]); err != nil {
		return err
	}
	h := r.header[:]
	tagType := h[0]
	size := int(h[1])<<16 | int(h[2])<<8 | int(h[3])
	ts := uint32(h[4])<<16 | uint32(h[5])<<8 | uint32(h[6]) | uint32(h[7])<<24
	switch tagType {
	case FLVTagAudio, FLVTagVideo, FLVTagScript:
	default:
		return fmt.Errorf("record: unknown FLV tag type %d", tagType)
	}
	if cap(r.buf) < size {
		r.buf = make([]byte, size)
	}
	data := r.buf[:size]
	if _, err := io.ReadFull(r.r, data); err != nil {
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	// r.prev is a field rather than a local array so it does not escape to the
	// heap on every call through io.ReadFull's io.Reader interface.
	if _, err := io.ReadFull(r.r, r.prev[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	*tag = FLVTag{Type: tagType, Timestamp: ts, Data: data}
	return nil
}
