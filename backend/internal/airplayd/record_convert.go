package airplayd

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// recordAudioGapSamples is how far the wall-clock timestamp of an audio block
// must run ahead of the continuous audio timeline before the MP4 conversion
// inserts silence to re-align (50 ms at 48 kHz). Smaller differences are
// arrival jitter of the PCM chunks, not missing audio.
const recordAudioGapSamples = 48000 / 20

// convertRecordingToMP4 rewrites a finished MKV recording as MP4: the H.264
// video samples are copied unchanged and the 48 kHz stereo PCM soundtrack is
// encoded to AAC-LC with the FFmpeg runtime's native encoder. The MP4 is
// assembled under a temporary ".partial" name and renamed into place only
// once it is complete, so a failed conversion never leaves a broken .mp4
// behind; the Matroska file stays untouched for the caller to remove.
func convertRecordingToMP4(mkvPath, mp4Path string) (record.Stats, error) {
	// A recording recovered after a crash may be cut off mid-cluster; the
	// lenient reader returns every complete block before the cut and treats
	// the truncated tail as the end of the stream.
	r, err := record.OpenMKVLenient(mkvPath)
	if err != nil {
		return record.Stats{}, err
	}
	defer r.Close()
	info := r.Info()
	if info.Video == nil && info.Audio == nil {
		return record.Stats{}, errors.New("錄影檔沒有可轉換的軌道")
	}
	var videoSpec *record.MP4VideoSpec
	if info.Video != nil {
		videoSpec = &record.MP4VideoSpec{Width: info.Video.Width, Height: info.Video.Height, AvcC: info.Video.AvcC}
	}
	var audioSpec *record.MP4AudioSpec
	var enc *decode.AACEncoder
	if info.Audio != nil {
		if info.Audio.SampleRate != 48000 || info.Audio.Channels != 2 || info.Audio.BitDepth != 16 {
			return record.Stats{}, fmt.Errorf("不支援的錄影音訊格式：%d Hz、%d 聲道、%d-bit", info.Audio.SampleRate, info.Audio.Channels, info.Audio.BitDepth)
		}
		enc, err = decode.NewAACEncoder(decode.AACEncoderOptions{SampleRate: 48000, Channels: 2, BitRate: decode.DefaultAACBitRate})
		if err != nil {
			return record.Stats{}, err
		}
		defer enc.Close()
		audioSpec = &record.MP4AudioSpec{
			SampleRate:          48000,
			Channels:            2,
			AudioSpecificConfig: enc.ExtraData(),
			EncoderDelay:        enc.InitialPadding(),
		}
	}

	tmp := mp4Path + ".partial"
	_ = os.Remove(tmp)
	// Fast start puts the moov ahead of the mdat, so the converted recording
	// plays from the start over progressive download or streaming.
	w, err := record.NewMP4WriterFastStart(tmp, videoSpec, audioSpec)
	if err != nil {
		return record.Stats{}, err
	}
	fail := func(err error) (record.Stats, error) {
		_, _ = w.Close()
		_ = os.Remove(tmp)
		return record.Stats{}, err
	}

	originMs := int64(-1)
	audio := audioTimeline{enc: enc}
	if enc != nil {
		audio.padding = int64(enc.InitialPadding())
	}
	for {
		block, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(err)
		}
		if originMs < 0 {
			originMs = block.TimeMs
		}
		ts := block.TimeMs - originMs
		if ts < 0 {
			ts = 0
		}
		switch block.Track {
		case 1:
			if videoSpec == nil {
				continue
			}
			// Next hands over a fresh block buffer; the writer takes it
			// as is, so the sample is read once and written once.
			if err := w.AddVideoOwned(ts, block.Key, block.Data); err != nil {
				return fail(err)
			}
		case 2:
			if enc == nil {
				continue
			}
			if err := audio.addPCM(w, ts, block.Data); err != nil {
				return fail(err)
			}
		}
	}
	if originMs < 0 {
		originMs = 0
	}
	w.MarkEnd(info.DurationMs - originMs)
	if enc != nil {
		if err := audio.finish(w); err != nil {
			return fail(err)
		}
	}
	stats, err := w.Close()
	if err != nil {
		_ = os.Remove(tmp)
		return record.Stats{}, err
	}
	if stats.Blocks == 0 {
		_ = os.Remove(tmp)
		return record.Stats{}, errors.New("錄影檔沒有可轉換的內容")
	}
	if err := os.Rename(tmp, mp4Path); err != nil {
		_ = os.Remove(tmp)
		return record.Stats{}, err
	}
	return stats, nil
}

// audioTimeline turns timestamped PCM blocks into a continuous AAC stream for
// the MP4 writer: chunks are placed on the sample timeline by their wall-clock
// timestamps, real gaps are filled with silence to keep audio in step with
// the picture, and small arrival jitter is absorbed by treating the PCM as
// continuous.
type audioTimeline struct {
	enc     *decode.AACEncoder
	padding int64
	next    int64 // input sample index the next PCM sample lands on
	started bool

	// The encoder packet held back until the next one arrives: every packet
	// but the last lasts a full AAC frame, and only the end of the input says
	// how long the last one is.
	held    []byte
	heldPTS int64 // media timeline position of the held packet, in samples
	packets int
}

func (a *audioTimeline) addPCM(w *record.MP4Writer, tsMs int64, pcm []byte) error {
	if len(pcm) < 4 {
		return nil
	}
	samples := len(pcm) / 4
	target := tsMs * (48000 / 1000)
	if !a.started {
		a.started = true
		if target > 0 {
			if err := a.silence(w, target); err != nil {
				return err
			}
		}
	} else if target > a.next+recordAudioGapSamples {
		if err := a.silence(w, target-a.next); err != nil {
			return err
		}
	}
	buf := make([]int16, samples*2)
	for i := range buf {
		buf[i] = int16(binary.LittleEndian.Uint16(pcm[i*2:]))
	}
	a.next += int64(samples)
	return a.encode(w, buf)
}

// silence feeds samples of digital silence to the encoder.
func (a *audioTimeline) silence(w *record.MP4Writer, samples int64) error {
	const chunk = 4800 // 100 ms
	zeros := make([]int16, chunk*2)
	for samples > 0 {
		n := min(samples, int64(chunk))
		a.next += n
		if err := a.encode(w, zeros[:n*2]); err != nil {
			return err
		}
		samples -= n
	}
	return nil
}

func (a *audioTimeline) encode(w *record.MP4Writer, pcm []int16) error {
	packets, err := a.enc.Encode(pcm)
	if err != nil {
		return err
	}
	for _, p := range packets {
		if err := a.emit(w, p); err != nil {
			return err
		}
	}
	return nil
}

func (a *audioTimeline) emit(w *record.MP4Writer, p decode.EncodedPacket) error {
	pts := p.PTS + a.padding
	if a.held != nil {
		if err := w.AddAudio(a.heldPTS, a.enc.FrameSize(), a.held); err != nil {
			return err
		}
	}
	a.held = p.Data
	a.heldPTS = pts
	a.packets++
	return nil
}

// finish flushes the encoder and writes the last packet with its true length.
func (a *audioTimeline) finish(w *record.MP4Writer) error {
	packets, err := a.enc.Flush()
	if err != nil {
		return err
	}
	for _, p := range packets {
		if err := a.emit(w, p); err != nil {
			return err
		}
	}
	if a.held == nil {
		return nil // no audio arrived: the MP4 has no audio track
	}
	// The last packet carries the remainder of the input, padded by the
	// encoder to a full AAC frame; its shorter sample duration trims that pad.
	frame := int64(a.enc.FrameSize())
	last := a.next - int64(a.packets-2)*frame
	if last < 1 {
		last = 1
	}
	if last > frame {
		last = frame
	}
	return w.AddAudio(a.heldPTS, int(last), a.held)
}
