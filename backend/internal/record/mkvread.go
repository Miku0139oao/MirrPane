package record

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
)

// MKVAudioSpec describes the audio track of a recording: the lossless PCM
// track of an MKV recording or the AAC track of an MP4 work file.
type MKVAudioSpec struct {
	Codec      AudioCodec
	SampleRate int
	Channels   int
	// BitDepth is the PCM sample width (16); zero for AAC.
	BitDepth int
	// AudioSpecificConfig is the AAC decoder configuration (CodecPrivate).
	AudioSpecificConfig []byte
	// EncoderDelay is the AAC encoder's priming in samples, decoded from the
	// track's CodecDelay (nanoseconds).
	EncoderDelay int
	// FrameSamples is the number of samples a full AAC frame decodes to,
	// decoded from the track's DefaultDuration; zero for PCM.
	FrameSamples int
}

// MKVInfo describes the tracks and duration of an MKV recording.
type MKVInfo struct {
	DurationMs int64
	Video      *VideoSpec
	Audio      *MKVAudioSpec
}

// MKVBlock is one media block of an MKV recording.
type MKVBlock struct {
	Track  byte // 1 = video (length-prefixed AVC sample), 2 = audio
	TimeMs int64
	Key    bool
	Data   []byte
	// AudioPTS and AudioDuration describe an AAC audio block: the frame
	// decodes to AudioDuration samples starting at sample AudioPTS on the
	// track's media timeline, where sample 0 is the first AAC frame (which
	// carries the encoder priming the track's EncoderDelay announces). Both
	// are zero for PCM blocks.
	AudioPTS      int64
	AudioDuration int
}

// maxMKVElement bounds the element payloads the reader buffers in memory
// (track headers, one media block).
const maxMKVElement = 64 << 20

// MKVReader reads back the files Writer produces: the track layout from the
// header, then every media block in file order. It exists for converting a
// finished recording to another container (MP4); the Matroska subset is the
// one Writer emits (no lacing, video track 1, audio track 2 as PCM
// SimpleBlocks or AAC frames as SimpleBlocks and BlockGroups).
type MKVReader struct {
	f    *os.File
	br   *bufio.Reader
	info MKVInfo

	scale      uint64 // TimestampScale (nanoseconds per tick)
	pos        int64  // file offset of the next byte to read
	segmentEnd int64  // file offset just past the Segment payload; 0 = unknown
	inCluster  bool
	clusterEnd int64
	clusterTS  int64 // ticks
	eof        bool
	// lenient makes Next treat a truncated tail (a file cut short by a crash
	// while the writer was flushing its last cluster) as the end of the file:
	// every complete block before the cut is returned, a partially written
	// block is dropped. Strict readers report the truncation as an error.
	lenient bool
	// aacPTS is the media sample position of the next AAC frame, accumulated
	// from the frames read so far (sample 0 is the first frame).
	aacPTS int64
}

// OpenMKV opens path and reads the EBML header, Info and Tracks, leaving the
// reader at the first Cluster.
func OpenMKV(path string) (*MKVReader, error) {
	return openMKV(path, false)
}

// OpenMKVLenient opens path like OpenMKV, but Next returns io.EOF instead of
// an error when the file is truncated at or inside any element after the
// header (the state a recording a crashed process left behind). A complete
// SimpleBlock before the truncation is still returned.
func OpenMKVLenient(path string) (*MKVReader, error) {
	return openMKV(path, true)
}

func openMKV(path string, lenient bool) (*MKVReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r := &MKVReader{f: f, br: bufio.NewReaderSize(f, 256*1024), scale: timestampScale, lenient: lenient}
	if err := r.readHeader(); err != nil {
		f.Close()
		return nil, err
	}
	return r, nil
}

// truncated turns an EOF or a short read into io.EOF when the reader is
// lenient. It reports whether the error was consumed.
func (r *MKVReader) truncated(err error) (bool, error) {
	if err != io.EOF && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	if !r.lenient {
		return false, err
	}
	r.eof = true
	return true, io.EOF
}

// Info reports the track layout and duration read from the header.
func (r *MKVReader) Info() MKVInfo { return r.info }

// Close closes the underlying file.
func (r *MKVReader) Close() error {
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

func (r *MKVReader) readByte() (byte, error) {
	b, err := r.br.ReadByte()
	if err != nil {
		return 0, err
	}
	r.pos++
	return b, nil
}

func (r *MKVReader) readFull(buf []byte) error {
	n, err := io.ReadFull(r.br, buf)
	r.pos += int64(n)
	if err == io.ErrUnexpectedEOF || err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (r *MKVReader) readN(n int64) ([]byte, error) {
	if n < 0 || n > maxMKVElement {
		return nil, fmt.Errorf("record: MKV element of %d bytes is out of range", n)
	}
	buf := make([]byte, n)
	if err := r.readFull(buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (r *MKVReader) discard(n int64) error {
	if n < 0 {
		return errors.New("record: invalid MKV element size")
	}
	got, err := io.CopyN(io.Discard, r.br, n)
	r.pos += got
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// readElementHeader reads one EBML element header: an ID with its marker bits
// kept (so the constants in mkv.go match) and a variable-length size. unknown
// is set for the all-ones size a live Segment declares.
func (r *MKVReader) readElementHeader() (id uint32, size int64, unknown bool, err error) {
	first, err := r.readByte()
	if err != nil {
		return 0, 0, false, err
	}
	if first == 0 {
		return 0, 0, false, errors.New("record: invalid MKV element ID")
	}
	idLen := 1
	for mask := byte(0x80); first&mask == 0; mask >>= 1 {
		idLen++
	}
	if idLen > 4 {
		return 0, 0, false, errors.New("record: invalid MKV element ID")
	}
	id = uint32(first)
	for i := 1; i < idLen; i++ {
		b, err := r.readByte()
		if err != nil {
			return 0, 0, false, io.ErrUnexpectedEOF
		}
		id = id<<8 | uint32(b)
	}
	first, err = r.readByte()
	if err != nil {
		return 0, 0, false, io.ErrUnexpectedEOF
	}
	if first == 0 {
		return 0, 0, false, errors.New("record: invalid MKV element size")
	}
	sizeLen := 1
	for mask := byte(0x80); first&mask == 0; mask >>= 1 {
		sizeLen++
	}
	if sizeLen > 8 {
		return 0, 0, false, errors.New("record: invalid MKV element size")
	}
	v := uint64(first & (0xff >> sizeLen))
	for i := 1; i < sizeLen; i++ {
		b, err := r.readByte()
		if err != nil {
			return 0, 0, false, io.ErrUnexpectedEOF
		}
		v = v<<8 | uint64(b)
	}
	allOnes := uint64(1)<<(7*sizeLen) - 1
	if v == allOnes {
		return id, 0, true, nil
	}
	if v > math.MaxInt64 {
		return 0, 0, false, errors.New("record: MKV element too large")
	}
	return id, int64(v), false, nil
}

// readHeader consumes the EBML header and the Segment's Info and Tracks.
func (r *MKVReader) readHeader() error {
	id, size, unknown, err := r.readElementHeader()
	if err == io.EOF {
		return errors.New("record: empty MKV file")
	}
	if err != nil {
		return fmt.Errorf("record: read MKV header: %w", err)
	}
	if id != 0x1a45dfa3 || unknown {
		return errors.New("record: not an EBML file")
	}
	if err := r.discard(size); err != nil {
		return fmt.Errorf("record: read MKV header: %w", err)
	}
	id, size, unknown, err = r.readElementHeader()
	if err != nil {
		return fmt.Errorf("record: read MKV segment: %w", err)
	}
	if id != 0x18538067 {
		return errors.New("record: MKV segment missing")
	}
	if !unknown {
		r.segmentEnd = r.pos + size
	}
	// Info and Tracks come before the first Cluster in every file Writer
	// produces; read top-level elements until the first Cluster.
	for {
		if r.segmentEnd > 0 && r.pos >= r.segmentEnd {
			return errors.New("record: MKV has no clusters")
		}
		id, size, unknown, err := r.readElementHeader()
		if err == io.EOF {
			return errors.New("record: MKV has no clusters")
		}
		if err != nil {
			return fmt.Errorf("record: read MKV element: %w", err)
		}
		if unknown {
			return errors.New("record: MKV element with unknown size before clusters")
		}
		switch id {
		case 0x1549a966: // Info
			payload, err := r.readN(size)
			if err != nil {
				return fmt.Errorf("record: read MKV info: %w", err)
			}
			if err := r.parseInfo(payload); err != nil {
				return err
			}
		case 0x1654ae6b: // Tracks
			payload, err := r.readN(size)
			if err != nil {
				return fmt.Errorf("record: read MKV tracks: %w", err)
			}
			if err := r.parseTracks(payload); err != nil {
				return err
			}
		case 0x1f43b675: // Cluster
			r.inCluster = true
			r.clusterEnd = r.pos + size
			r.clusterTS = 0
			if r.info.Video == nil && r.info.Audio == nil {
				return errors.New("record: MKV has no tracks")
			}
			return nil
		default:
			if err := r.discard(size); err != nil {
				return fmt.Errorf("record: skip MKV element: %w", err)
			}
		}
	}
}

func (r *MKVReader) parseInfo(payload []byte) error {
	var duration float64
	for len(payload) > 0 {
		id, size, hdr, ok := mkvChildHeader(payload)
		if !ok || size > uint64(len(payload)-hdr) {
			return errors.New("record: malformed MKV info")
		}
		body := payload[hdr : hdr+int(size)]
		payload = payload[hdr+int(size):]
		switch id {
		case 0x2ad7b1: // TimestampScale
			if v, ok := mkvUint(body); ok && v > 0 {
				r.scale = v
			}
		case 0x4489: // Duration (float, in TimestampScale units)
			if f, ok := mkvFloat(body); ok && f > 0 && f < 1e15 {
				duration = f
			}
		}
	}
	if duration > 0 {
		r.info.DurationMs = int64(math.Round(duration * float64(r.scale) / 1e6))
	}
	return nil
}

func (r *MKVReader) parseTracks(payload []byte) error {
	for len(payload) > 0 {
		id, size, hdr, ok := mkvChildHeader(payload)
		if !ok || size > uint64(len(payload)-hdr) {
			return errors.New("record: malformed MKV tracks")
		}
		body := payload[hdr : hdr+int(size)]
		payload = payload[hdr+int(size):]
		if id != 0xae { // TrackEntry
			continue
		}
		if err := r.parseTrackEntry(body); err != nil {
			return err
		}
	}
	return nil
}

func (r *MKVReader) parseTrackEntry(body []byte) error {
	var trackType uint64
	var codec string
	var priv []byte
	var width, height uint64
	var codecDelay, defaultDuration uint64
	var haveCodecDelay, haveDefaultDuration bool
	audio := MKVAudioSpec{SampleRate: 48000, Channels: 2, BitDepth: 16}
	for len(body) > 0 {
		id, size, hdr, ok := mkvChildHeader(body)
		if !ok || size > uint64(len(body)-hdr) {
			return errors.New("record: malformed MKV track entry")
		}
		child := body[hdr : hdr+int(size)]
		body = body[hdr+int(size):]
		switch id {
		case 0x83: // TrackType
			trackType, _ = mkvUint(child)
		case 0x86: // CodecID
			codec = string(child)
		case 0x63a2: // CodecPrivate
			priv = append([]byte(nil), child...)
		case 0x56aa: // CodecDelay, nanoseconds
			if v, ok := mkvUint(child); ok {
				codecDelay, haveCodecDelay = v, true
			}
		case 0x23e383: // DefaultDuration, nanoseconds
			if v, ok := mkvUint(child); ok {
				defaultDuration, haveDefaultDuration = v, true
			}
		case 0xe0: // Video
			if err := mkvWalk(child, func(id uint32, b []byte) {
				switch id {
				case 0xb0:
					width, _ = mkvUint(b)
				case 0xba:
					height, _ = mkvUint(b)
				}
			}); err != nil {
				return err
			}
		case 0xe1: // Audio
			if err := mkvWalk(child, func(id uint32, b []byte) {
				switch id {
				case 0xb5:
					if f, ok := mkvFloat(b); ok && f > 0 {
						audio.SampleRate = int(f)
					}
				case 0x9f:
					if v, ok := mkvUint(b); ok {
						audio.Channels = int(v)
					}
				case 0x6264:
					if v, ok := mkvUint(b); ok {
						audio.BitDepth = int(v)
					}
				}
			}); err != nil {
				return err
			}
		}
	}
	switch trackType {
	case 1:
		if codec != "V_MPEG4/ISO/AVC" || width == 0 || height == 0 || len(priv) == 0 {
			return fmt.Errorf("record: unsupported MKV video track (%s)", codec)
		}
		r.info.Video = &VideoSpec{Width: int(width), Height: int(height), AvcC: priv}
	case 2:
		switch codec {
		case "A_PCM/INT/LIT":
			audio.Codec = AudioPCM
			r.info.Audio = &audio
		case "A_AAC":
			if len(priv) == 0 {
				return errors.New("record: AAC track has no AudioSpecificConfig")
			}
			if audio.SampleRate <= 0 || audio.Channels <= 0 {
				return fmt.Errorf("record: unsupported MKV AAC format (%d Hz, %d channels)", audio.SampleRate, audio.Channels)
			}
			frameSamples := 1024
			if haveDefaultDuration && defaultDuration > 0 {
				if v := int(math.Round(float64(defaultDuration) * float64(audio.SampleRate) / 1e9)); v > 0 {
					frameSamples = v
				}
			}
			delay := 0
			if haveCodecDelay && codecDelay > 0 {
				if v := int(math.Round(float64(codecDelay) * float64(audio.SampleRate) / 1e9)); v > 0 {
					delay = v
				}
			}
			r.info.Audio = &MKVAudioSpec{
				Codec:               AudioAAC,
				SampleRate:          audio.SampleRate,
				Channels:            audio.Channels,
				AudioSpecificConfig: priv,
				EncoderDelay:        delay,
				FrameSamples:        frameSamples,
			}
		default:
			return fmt.Errorf("record: unsupported MKV audio track (%s)", codec)
		}
	}
	return nil
}

// mkvWalk calls fn for every child element of an already-buffered element.
func mkvWalk(body []byte, fn func(id uint32, payload []byte)) error {
	for len(body) > 0 {
		id, size, hdr, ok := mkvChildHeader(body)
		if !ok || size > uint64(len(body)-hdr) {
			return errors.New("record: malformed MKV element")
		}
		fn(id, body[hdr:hdr+int(size)])
		body = body[hdr+int(size):]
	}
	return nil
}

// mkvChildHeader reads a child element header from a buffered payload and
// returns the header's length. Writer emits every size in the eight-byte form;
// the reader accepts any width.
func mkvChildHeader(b []byte) (id uint32, size uint64, hdr int, ok bool) {
	if len(b) < 2 {
		return 0, 0, 0, false
	}
	first := b[0]
	if first == 0 {
		return 0, 0, 0, false
	}
	idLen := 1
	for mask := byte(0x80); first&mask == 0; mask >>= 1 {
		idLen++
	}
	if idLen > 4 || len(b) < idLen+1 {
		return 0, 0, 0, false
	}
	for _, c := range b[:idLen] {
		id = id<<8 | uint32(c)
	}
	first = b[idLen]
	if first == 0 {
		return 0, 0, 0, false
	}
	sizeLen := 1
	for mask := byte(0x80); first&mask == 0; mask >>= 1 {
		sizeLen++
	}
	if sizeLen > 8 || len(b) < idLen+sizeLen {
		return 0, 0, 0, false
	}
	v := uint64(first & (0xff >> sizeLen))
	for _, c := range b[idLen+1 : idLen+sizeLen] {
		v = v<<8 | uint64(c)
	}
	if v == uint64(1)<<(7*sizeLen)-1 {
		return 0, 0, 0, false // unknown size is not valid for these elements
	}
	return id, v, idLen + sizeLen, true
}

func mkvUint(b []byte) (uint64, bool) {
	if len(b) == 0 || len(b) > 8 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v, true
}

func mkvSint(b []byte) (int64, bool) {
	if len(b) == 0 || len(b) > 8 {
		return 0, false
	}
	v := int64(int8(b[0]))
	for _, c := range b[1:] {
		v = v<<8 | int64(c)
	}
	return v, true
}

func mkvFloat(b []byte) (float64, bool) {
	switch len(b) {
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b))), true
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(b)), true
	}
	return 0, false
}

// Next returns the next media block in file order, or io.EOF after the last
// cluster. The block's Data is a fresh slice the caller owns.
func (r *MKVReader) Next() (MKVBlock, error) {
	for {
		if r.eof {
			return MKVBlock{}, io.EOF
		}
		if r.inCluster && r.pos >= r.clusterEnd {
			r.inCluster = false
		}
		if !r.inCluster {
			if r.segmentEnd > 0 && r.pos >= r.segmentEnd {
				r.eof = true
				return MKVBlock{}, io.EOF
			}
			id, size, unknown, err := r.readElementHeader()
			if err == io.EOF {
				r.eof = true
				return MKVBlock{}, io.EOF
			}
			if err != nil {
				if ok, eof := r.truncated(err); ok {
					return MKVBlock{}, eof
				}
				return MKVBlock{}, fmt.Errorf("record: read MKV element: %w", err)
			}
			if unknown {
				return MKVBlock{}, errors.New("record: unexpected MKV element with unknown size")
			}
			if id == 0x1f43b675 { // Cluster
				r.inCluster = true
				r.clusterEnd = r.pos + size
				r.clusterTS = 0
				continue
			}
			if err := r.discard(size); err != nil {
				if ok, eof := r.truncated(err); ok {
					return MKVBlock{}, eof
				}
				return MKVBlock{}, fmt.Errorf("record: skip MKV element: %w", err)
			}
			continue
		}
		// Inside a cluster: Timestamp and SimpleBlock are the elements Writer
		// emits; anything else is skipped.
		if r.pos >= r.clusterEnd {
			r.inCluster = false
			continue
		}
		id, size, unknown, err := r.readElementHeader()
		if err != nil {
			if ok, eof := r.truncated(err); ok {
				return MKVBlock{}, eof
			}
			return MKVBlock{}, fmt.Errorf("record: read MKV cluster: %w", err)
		}
		if unknown {
			return MKVBlock{}, errors.New("record: MKV cluster element with unknown size")
		}
		switch id {
		case 0xe7: // Timestamp
			buf, err := r.readN(size)
			if err != nil {
				if ok, eof := r.truncated(err); ok {
					return MKVBlock{}, eof
				}
				return MKVBlock{}, err
			}
			if v, ok := mkvUint(buf); ok {
				r.clusterTS = int64(v)
			}
		case 0xa3, 0xa0: // SimpleBlock, BlockGroup
			buf, err := r.readN(size)
			if err != nil {
				if ok, eof := r.truncated(err); ok {
					return MKVBlock{}, eof
				}
				return MKVBlock{}, err
			}
			var block parsedBlock
			if id == 0xa3 {
				block, err = parseSimpleBlock(buf)
			} else {
				// A BlockGroup carries a Block plus optional timing elements:
				// DiscardPadding trims a short AAC frame's trailing padding.
				block, err = parseBlockGroup(buf)
			}
			if err != nil {
				return MKVBlock{}, err
			}
			return r.finishBlock(block), nil
		default:
			if err := r.discard(size); err != nil {
				if ok, eof := r.truncated(err); ok {
					return MKVBlock{}, eof
				}
				return MKVBlock{}, fmt.Errorf("record: skip MKV cluster element: %w", err)
			}
		}
	}
}

type parsedBlock struct {
	block              MKVBlock
	relTicks           int64
	discardNs          int64 // DiscardPadding (ns); positive trims the end of the block
	blockDurationTicks int64 // BlockDuration in Track Ticks, 0 when absent
}

// finishBlock stamps a parsed block with its absolute millisecond timestamp
// and, for an AAC frame, its sample position and decoded duration on the
// track's media timeline.
func (r *MKVReader) finishBlock(pb parsedBlock) MKVBlock {
	b := pb.block
	ticks := r.clusterTS + pb.relTicks
	b.TimeMs = ticks * int64(r.scale) / timestampScale
	if b.Track == 2 && r.info.Audio != nil && r.info.Audio.Codec == AudioAAC {
		frame := r.info.Audio.FrameSamples
		rate := float64(r.info.Audio.SampleRate)
		dur := frame
		switch {
		case pb.discardNs > 0:
			// Trailing padding of a short frame: full frame minus the
			// discarded samples.
			pad := int(math.Round(float64(pb.discardNs) * rate / 1e9))
			dur = frame - pad
		case pb.blockDurationTicks > 0:
			ns := float64(pb.blockDurationTicks) * float64(r.scale)
			dur = int(math.Round(ns * rate / 1e9))
		}
		if dur < 1 {
			dur = 1
		}
		if dur > frame {
			dur = frame
		}
		b.AudioPTS = r.aacPTS
		b.AudioDuration = dur
		r.aacPTS += int64(dur)
	}
	return b
}

// parseBlockGroup decodes the children of a BlockGroup: the Block (the same
// layout as a SimpleBlock payload without a keyframe flag) and the optional
// DiscardPadding and BlockDuration timing elements.
func parseBlockGroup(buf []byte) (parsedBlock, error) {
	var out parsedBlock
	var discardNs, blockDuration int64
	var found bool
	for len(buf) > 0 {
		id, size, hdr, ok := mkvChildHeader(buf)
		if !ok || size > uint64(len(buf)-hdr) {
			return parsedBlock{}, errors.New("record: malformed MKV block group")
		}
		child := buf[hdr : hdr+int(size)]
		buf = buf[hdr+int(size):]
		switch id {
		case 0xa1: // Block
			pb, err := parseSimpleBlock(child)
			if err != nil {
				return parsedBlock{}, err
			}
			// The keyframe flag bit is not used in a Block inside a
			// BlockGroup (blocks are keyframes unless a ReferenceBlock is
			// present).
			pb.block.Key = false
			out = pb
			found = true
		case 0x75a2: // DiscardPadding, signed nanoseconds
			if v, ok := mkvSint(child); ok {
				discardNs = v
			}
		case 0x9b: // BlockDuration, Track Ticks
			if v, ok := mkvUint(child); ok {
				blockDuration = int64(v)
			}
		}
	}
	if !found {
		return parsedBlock{}, errors.New("record: MKV block group has no block")
	}
	out.discardNs = discardNs
	out.blockDurationTicks = blockDuration
	return out, nil
}

// parseSimpleBlock decodes a SimpleBlock payload: track number, int16
// timestamp relative to the cluster, flags and the frame data. The frame
// data aliases buf without copying: Next hands over the freshly read element
// buffer, so each returned block still owns its bytes.
func parseSimpleBlock(buf []byte) (parsedBlock, error) {
	var out parsedBlock
	if len(buf) < 4 {
		return out, errors.New("record: MKV block too short")
	}
	first := buf[0]
	if first == 0 {
		return out, errors.New("record: invalid MKV block track number")
	}
	trackLen := 1
	for mask := byte(0x80); first&mask == 0; mask >>= 1 {
		trackLen++
	}
	if trackLen > 8 || len(buf) < trackLen+3 {
		return out, errors.New("record: invalid MKV block track number")
	}
	v := uint64(first & (0xff >> trackLen))
	for _, c := range buf[1:trackLen] {
		v = v<<8 | uint64(c)
	}
	if v == 0 || v > 255 {
		return out, fmt.Errorf("record: MKV block track %d out of range", v)
	}
	flags := buf[trackLen+2]
	if flags&0x06 != 0 {
		return out, errors.New("record: laced MKV blocks are not supported")
	}
	out.relTicks = int64(int16(binary.BigEndian.Uint16(buf[trackLen : trackLen+2])))
	out.block.Track = byte(v)
	out.block.Key = flags&0x80 != 0
	out.block.Data = buf[trackLen+3:]
	return out, nil
}
