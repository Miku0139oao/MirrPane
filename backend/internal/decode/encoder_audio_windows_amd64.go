package decode

import (
	"errors"
	"fmt"
	"unsafe"
)

// The native FFmpeg AAC encoder is the audio encoder the Windows runtime
// carries. It exists for recording: MP4 players do not accept the raw PCM the
// recorder captures, so an MP4 recording transcodes its 48 kHz stereo
// soundtrack to AAC-LC while the H.264 video is copied unchanged.

// AACEncoderOptions configures an AAC-LC encoder.
type AACEncoderOptions struct {
	// SampleRate and Channels are the PCM input format; the recorder captures
	// 48000 Hz stereo.
	SampleRate int
	Channels   int
	// BitRate is the target bit rate in bits per second; 0 picks 256 kbit/s.
	BitRate int
}

// DefaultAACBitRate is the AAC bit rate used when AACEncoderOptions.BitRate
// is zero.
const DefaultAACBitRate = 256000

// AACEncoder encodes interleaved 16-bit PCM into AAC-LC access units with
// FFmpeg's native encoder. It is not safe for concurrent use; the recorder
// calls it under its own lock.
type AACEncoder struct {
	ff         *ffmpegAPI
	ctx        *codecContext
	frame      *avFrame
	packet     *avPacket
	sampleRate int
	channels   int
	frameSize  int
	bitRate    int
	padding    int
	extra      []byte
	// stage buffers interleaved samples across Encode calls: carry valid
	// samples sit at the front and the rest of the slice takes the next input.
	// Reusing one slice keeps the steady-state encode allocation-free.
	stage []int16
	carry int
	// nextPTS is the input sample index of the next frame to send.
	nextPTS int64
	closed  bool
	flushed bool
}

// AACEncoderAvailable reports whether the loaded FFmpeg runtime carries the
// native AAC encoder. A runtime built without it can still record MKV.
func AACEncoderAvailable() bool {
	f, err := loadFFmpeg()
	if err != nil || f.findEncoder == nil {
		return false
	}
	return f.findEncoder("aac") != 0
}

// NewAACEncoder opens the native AAC encoder for the given PCM format.
// ExtraData returns the AudioSpecificConfig the MP4 audio track needs before
// the first frame arrives.
func NewAACEncoder(opts AACEncoderOptions) (*AACEncoder, error) {
	f, err := loadFFmpeg()
	if err != nil {
		return nil, err
	}
	if f.findEncoder == nil || f.sendFrame == nil || f.receivePacket == nil || f.frameGetBuffer == nil {
		return nil, errors.New("encode: this FFmpeg runtime has no AAC encoder")
	}
	codec := f.findEncoder("aac")
	if codec == 0 {
		return nil, errors.New("encode: the AAC encoder is not available")
	}
	if opts.SampleRate < 8000 || opts.SampleRate > 96000 {
		return nil, fmt.Errorf("encode: unsupported AAC sample rate %d", opts.SampleRate)
	}
	if opts.Channels != 1 && opts.Channels != 2 {
		return nil, fmt.Errorf("encode: unsupported AAC channel count %d", opts.Channels)
	}
	bitRate := opts.BitRate
	if bitRate <= 0 {
		bitRate = DefaultAACBitRate
	}

	ctx := f.allocContext(codec)
	if ctx == nil {
		return nil, errors.New("encode: allocate AAC encoder context")
	}
	e := &AACEncoder{ff: f, sampleRate: opts.SampleRate, channels: opts.Channels, bitRate: bitRate}
	layout := channelLayout{Order: channelOrderNative, Channels: int32(opts.Channels), Mask: layoutStereo}
	if opts.Channels == 1 {
		layout.Mask = 4 // AV_CH_LAYOUT_MONO
	}
	ctx.SampleRate = int32(opts.SampleRate)
	ctx.SampleFmt = sampleFmtFLTP
	ctx.ChannelLayout = layout
	ctx.BitRate = int64(bitRate)
	ctx.TimeBase = rational{Num: 1, Den: int32(opts.SampleRate)} // timestamps are sample indices
	ctx.Flags |= flagGlobalHeader
	if ret := f.openCodec(ctx, codec, 0); ret < 0 {
		f.freeContext(&ctx)
		return nil, f.error("open AAC encoder", ret)
	}
	e.ctx = ctx
	e.frameSize = int(ctx.FrameSize)
	if e.frameSize <= 0 {
		e.frameSize = 1024
	}
	e.padding = int(ctx.InitialPadding)
	if ctx.ExtraData != nil && ctx.ExtraDataSize > 0 {
		e.extra = append([]byte(nil), unsafe.Slice(ctx.ExtraData, int(ctx.ExtraDataSize))...)
	}
	if len(e.extra) == 0 {
		e.Close()
		return nil, errors.New("encode: AAC encoder produced no stream configuration")
	}
	e.frame = f.frameAlloc()
	e.packet = f.packetAlloc()
	if e.frame == nil || e.packet == nil {
		e.Close()
		return nil, errors.New("encode: allocate AAC buffers")
	}
	return e, nil
}

// ExtraData returns the AudioSpecificConfig (the AAC decoder configuration)
// the encoder announced when it opened.
func (e *AACEncoder) ExtraData() []byte {
	return append([]byte(nil), e.extra...)
}

// FrameSize reports the number of samples per channel in a full AAC frame
// (1024).
func (e *AACEncoder) FrameSize() int {
	return e.frameSize
}

// InitialPadding reports the number of leading priming samples the encoder
// inserts. A player must discard them (an MP4 edit list does) to line the
// decoded audio up with the recorded timeline.
func (e *AACEncoder) InitialPadding() int {
	return e.padding
}

// Encode buffers interleaved 16-bit PCM and returns whatever AAC frames the
// buffered samples completed. Packet PTS values are input sample indices at
// the encoder's sample rate (see EncodedPacket).
func (e *AACEncoder) Encode(pcm []int16) ([]EncodedPacket, error) {
	if e.closed || e.ctx == nil {
		return nil, errors.New("encode: AAC encoder is closed")
	}
	if e.flushed {
		return nil, errors.New("encode: AAC encoder is already flushed")
	}
	if len(pcm)%e.channels != 0 {
		return nil, errors.New("encode: PCM length is not a whole number of samples")
	}
	frameSamples := e.frameSize * e.channels
	if e.stage == nil {
		e.stage = make([]int16, 2*frameSamples)
	}
	var out []EncodedPacket
	for len(pcm) > 0 {
		space := len(e.stage) - e.carry
		n := min(space, len(pcm))
		copy(e.stage[e.carry:], pcm[:n])
		e.carry += n
		pcm = pcm[n:]
		for e.carry >= frameSamples {
			packets, err := e.encodeFrame(e.stage[:frameSamples], e.frameSize)
			out = append(out, packets...)
			if err != nil {
				return out, err
			}
			rem := e.carry - frameSamples
			copy(e.stage[:rem], e.stage[frameSamples:e.carry])
			e.carry = rem
		}
	}
	return out, nil
}

// Flush encodes the buffered remainder as the last (short) frame and drains
// the frames the encoder still holds. Call it once when the recording ends;
// the encoder cannot be used after.
func (e *AACEncoder) Flush() ([]EncodedPacket, error) {
	if e.closed || e.ctx == nil {
		return nil, errors.New("encode: AAC encoder is closed")
	}
	if e.flushed {
		return nil, nil
	}
	e.flushed = true
	var out []EncodedPacket
	if e.carry > 0 {
		nb := e.carry / e.channels
		packets, err := e.encodeFrame(e.stage[:e.carry], nb)
		out = append(out, packets...)
		e.carry = 0
		if err != nil {
			return out, err
		}
	}
	packets, err := e.send(nil)
	out = append(out, packets...)
	return out, err
}

// encodeFrame converts nb interleaved s16 samples into one FLTP frame and
// sends it to the encoder.
func (e *AACEncoder) encodeFrame(samples []int16, nb int) ([]EncodedPacket, error) {
	f := e.ff
	f.frameUnref(e.frame)
	e.frame.Format = sampleFmtFLTP
	e.frame.SampleRate = int32(e.sampleRate)
	e.frame.ChannelLayout = channelLayout{Order: channelOrderNative, Channels: int32(e.channels), Mask: layoutStereo}
	if e.channels == 1 {
		e.frame.ChannelLayout.Mask = 4
	}
	e.frame.Samples = int32(nb)
	e.frame.PTS = e.nextPTS
	if ret := f.frameGetBuffer(e.frame, 0); ret < 0 {
		return nil, f.error("allocate AAC frame", ret)
	}
	for ch := 0; ch < e.channels; ch++ {
		if e.frame.Data[ch] == nil {
			return nil, errors.New("encode: AAC frame has no channel plane")
		}
		dst := unsafe.Slice((*float32)(unsafe.Pointer(e.frame.Data[ch])), nb)
		for i := 0; i < nb; i++ {
			dst[i] = float32(samples[i*e.channels+ch]) / 32768
		}
	}
	e.nextPTS += int64(nb)
	packets, err := e.send(e.frame)
	// The encoder copies the samples before returning, so the buffer can be
	// reused by the next frame.
	f.frameUnref(e.frame)
	return packets, err
}

// send hands frame (or nil to flush) to the encoder and collects the packets
// it returns. When the encoder's input queue is full the queued packets are
// drained first and the frame is retried.
func (e *AACEncoder) send(frame *avFrame) ([]EncodedPacket, error) {
	f := e.ff
	var out []EncodedPacket
	for {
		ret := f.sendFrame(e.ctx, frame)
		if ret == errorAgain {
			packets, err := e.drain()
			out = append(out, packets...)
			if err != nil {
				return out, err
			}
			continue
		}
		if ret < 0 && ret != errorEOF {
			return out, f.error("send samples to AAC encoder", ret)
		}
		packets, err := e.drain()
		out = append(out, packets...)
		return out, err
	}
}

// drain receives every ready packet, stopping at EAGAIN or at EOF after a
// flush.
func (e *AACEncoder) drain() ([]EncodedPacket, error) {
	f := e.ff
	var out []EncodedPacket
	for {
		ret := f.receivePacket(e.ctx, e.packet)
		if ret == errorAgain || ret == errorEOF {
			return out, nil
		}
		if ret < 0 {
			return out, f.error("read AAC packet from encoder", ret)
		}
		var data []byte
		if e.packet.Data != nil && e.packet.Size > 0 {
			data = append([]byte(nil), unsafe.Slice(e.packet.Data, int(e.packet.Size))...)
		}
		pts := e.packet.PTS
		f.packetUnref(e.packet)
		if len(data) > 0 {
			out = append(out, EncodedPacket{Data: data, PTS: pts, Keyframe: true})
		}
	}
}

// Close releases the native encoder. It is safe to call more than once.
func (e *AACEncoder) Close() {
	if e == nil || e.closed {
		return
	}
	e.closed = true
	f := e.ff
	if f == nil {
		return
	}
	if e.frame != nil {
		f.frameFree(&e.frame)
	}
	if e.packet != nil {
		f.packetFree(&e.packet)
	}
	if e.ctx != nil {
		f.freeContext(&e.ctx)
	}
}
