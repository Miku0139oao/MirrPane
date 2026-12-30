package airplayd

import (
	"fmt"
	"sync"

	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// Default bounds for a recording worker's queue. A 4K passthrough sample is
// typically tens of kilobytes and a 20 ms stereo PCM chunk is 3840 bytes, so
// the byte cap holds several seconds of a high-bitrate stream while keeping
// memory bounded when the disk stalls.
const (
	recordQueueMaxItems = 4096
	recordQueueMaxBytes = 64 << 20
	// recordQueueKeepCap is the largest idle backing array retained once the
	// worker queue drains after a disk-stall burst.
	recordQueueKeepCap = 128
)

type recordWorkKind uint8

const (
	recordWorkVideo recordWorkKind = iota
	recordWorkAudio
	recordWorkTick
	recordWorkClose
)

// recordAudioOptions configures the audio track of a recording work file.
type recordAudioOptions struct {
	withAudio bool
	// aac asks the worker to encode the captured PCM to AAC-LC and write
	// A_AAC frames to the work file (an MP4 recording when the encoder is
	// available at Start). When the encoder cannot be opened the worker falls
	// back to the lossless PCM track, which the MP4 conversion then encodes as
	// before.
	aac bool
	// openAAC opens the AAC encoder on the worker goroutine; nil uses the
	// FFmpeg runtime's native encoder at the MP4 recording quality.
	openAAC func() (recordAACEncoder, error)
}

// recordWork is one queued recording file operation: a passthrough video
// sample, an audio chunk, a wall-clock tick, or the close request with the
// capture's end hint. data is owned by the worker once queued.
type recordWork struct {
	kind     recordWorkKind
	ts       int64
	hasEnd   bool
	keyframe bool
	data     []byte
}

// recordWorker owns a recording's Matroska file on its own goroutine.
// Producer threads (the frame sink, the audio path, the wall-clock ticker and
// the encoding worker) only append timestamped items to its bounded FIFO, so
// a slow disk never stalls them or the recorder's mutex. Every record.Writer
// call, including opening and closing the file, happens here.
type recordWorker struct {
	path     string
	video    *record.VideoSpec
	audio    recordAudioOptions
	maxItems int
	maxBytes int
	// hook is a test seam called on the worker goroutine before a media item
	// reaches the writer; closeHook runs before the file is closed.
	hook      func(recordWork)
	closeHook func()
	// onError is called on its own goroutine when opening or writing the file
	// fails, so the recorder ends promptly with the reason.
	onError func(note string)

	mu           sync.Mutex
	cond         *sync.Cond
	queue        []recordWork
	queueBase    []recordWork
	bytes        int
	closing      bool
	busy         bool
	opened       bool
	closed       bool
	notified     bool
	writer       *record.Writer
	openErr      error
	writeErr     error
	closeErr     error
	stats        record.Stats
	written      uint64
	droppedVideo uint64
	droppedAudio uint64
	done         chan struct{}
}

func newRecordWorker(path string, video *record.VideoSpec, audio recordAudioOptions, maxItems, maxBytes int, hook func(recordWork), closeHook func(), onError func(string)) *recordWorker {
	if maxItems <= 0 {
		maxItems = recordQueueMaxItems
	}
	if maxBytes <= 0 {
		maxBytes = recordQueueMaxBytes
	}
	wk := &recordWorker{
		path:      path,
		video:     video,
		audio:     audio,
		maxItems:  maxItems,
		maxBytes:  maxBytes,
		hook:      hook,
		closeHook: closeHook,
		onError:   onError,
		done:      make(chan struct{}),
	}
	wk.cond = sync.NewCond(&wk.mu)
	go wk.run()
	return wk
}

// openWorkerAAC opens the AAC encoder for a work file that captures AAC. On
// any failure it reports nil and the worker records the lossless PCM track so
// the MP4 conversion encodes the audio after the fact, as MKV recordings do.
func openWorkerAAC(opts recordAudioOptions) recordAACEncoder {
	if !opts.withAudio || !opts.aac {
		return nil
	}
	open := opts.openAAC
	if open == nil {
		open = openRecordAACEncoder
	}
	enc, err := open()
	if err != nil || enc == nil {
		if enc != nil {
			enc.Close()
		}
		return nil
	}
	// The work file's track header is written once, before any frame: an
	// encoder that cannot describe its stream can only be replaced by PCM.
	if enc.FrameSize() <= 0 || enc.InitialPadding() < 0 || len(enc.ExtraData()) == 0 {
		enc.Close()
		return nil
	}
	return enc
}

// run opens the recording file (off the recorder's mutex) and then applies the
// queued items in order until the close request is reached. For an AAC work
// file the captured PCM is encoded on this goroutine and the resulting frames
// are muxed as an A_AAC track; the frame timeline (leading silence, gap fill,
// priming, final frame trim) is the one the MP4 conversion applies to PCM.
func (wk *recordWorker) run() {
	defer close(wk.done)
	enc := openWorkerAAC(wk.audio)
	if enc != nil {
		defer enc.Close()
	}
	var audioSpec *record.AudioSpec
	if wk.audio.withAudio {
		if enc != nil {
			audioSpec = &record.AudioSpec{
				Codec:               record.AudioAAC,
				SampleRate:          48000,
				Channels:            2,
				AudioSpecificConfig: enc.ExtraData(),
				EncoderDelay:        enc.InitialPadding(),
				FrameSamples:        enc.FrameSize(),
			}
		} else {
			audioSpec = &record.AudioSpec{Codec: record.AudioPCM, SampleRate: 48000, Channels: 2, BitDepth: 16}
		}
	}
	var timeline *audioTimeline
	if enc != nil {
		timeline = &audioTimeline{enc: enc, padding: int64(enc.InitialPadding())}
	}
	w, err := record.NewWriterWithAudio(wk.path, wk.video, audioSpec)
	wk.mu.Lock()
	wk.opened = true
	if err != nil {
		wk.openErr = err
	} else {
		wk.writer = w
		wk.written = w.Bytes()
	}
	wk.cond.Broadcast()
	wk.mu.Unlock()
	if err != nil {
		wk.notifyError("無法建立錄影檔：" + err.Error())
	}

	for {
		wk.mu.Lock()
		for len(wk.queue) == 0 {
			wk.cond.Wait()
		}
		item := wk.popQueueLocked()
		wk.bytes -= len(item.data)
		wk.busy = true
		w := wk.writer
		failed := wk.openErr != nil || wk.writeErr != nil
		wk.mu.Unlock()

		if item.kind == recordWorkClose {
			if wk.closeHook != nil {
				wk.closeHook()
			}
			var stats record.Stats
			var closeErr error
			if w != nil {
				var flushErr error
				if timeline != nil && !failed {
					// Flush the encoder and queue the final frame with its true
					// duration before the file closes. A recording that already
					// failed to write does not flush a broken audio stream.
					flushErr = timeline.finish(w)
				}
				if item.hasEnd {
					w.MarkEnd(item.ts)
				}
				stats, closeErr = w.Close()
				if closeErr == nil {
					closeErr = flushErr
				}
			}
			wk.mu.Lock()
			wk.stats = stats
			wk.closeErr = closeErr
			wk.closed = true
			wk.busy = false
			wk.cond.Broadcast()
			wk.mu.Unlock()
			return
		}
		if w != nil && !failed {
			if wk.hook != nil {
				wk.hook(item)
			}
			var opErr error
			switch item.kind {
			case recordWorkVideo:
				opErr = w.AddVideoOwned(item.ts, item.keyframe, item.data)
			case recordWorkAudio:
				if timeline != nil {
					opErr = timeline.addPCM(w, item.ts, item.data)
				} else {
					opErr = w.AddAudio(item.ts, item.data)
				}
			case recordWorkTick:
				opErr = w.Tick(item.ts)
			}
			if opErr != nil {
				wk.mu.Lock()
				if wk.writeErr == nil {
					wk.writeErr = opErr
				}
				wk.mu.Unlock()
				wk.notifyError("寫入錄影檔失敗：" + opErr.Error())
			}
		}
		wk.mu.Lock()
		if w != nil {
			wk.written = w.Bytes()
		}
		wk.busy = false
		wk.cond.Broadcast()
		wk.mu.Unlock()
	}
}

func (wk *recordWorker) appendQueueLocked(item recordWork) {
	if len(wk.queue) == 0 && len(wk.queueBase) > 0 {
		wk.queue = wk.queueBase[:0]
	} else if len(wk.queueBase) > 0 && len(wk.queue) == cap(wk.queue) && cap(wk.queue) < cap(wk.queueBase) {
		n := copy(wk.queueBase, wk.queue)
		clear(wk.queueBase[n:])
		wk.queue = wk.queueBase[:n]
	}
	wk.queue = append(wk.queue, item)
	if cap(wk.queue) > cap(wk.queueBase) {
		wk.queueBase = wk.queue[:cap(wk.queue)]
	}
}

func (wk *recordWorker) popQueueLocked() recordWork {
	item := wk.queue[0]
	var zero recordWork
	wk.queue[0] = zero
	wk.queue = wk.queue[1:]
	if len(wk.queue) == 0 {
		if cap(wk.queueBase) > recordQueueKeepCap {
			wk.queueBase = nil
			wk.queue = nil
		} else if len(wk.queueBase) > 0 {
			wk.queue = wk.queueBase[:0]
		}
		return item
	}
	if len(wk.queueBase) >= 64 && cap(wk.queue) <= cap(wk.queueBase)/2 {
		n := copy(wk.queueBase, wk.queue)
		clear(wk.queueBase[n:])
		wk.queue = wk.queueBase[:n]
	}
	return item
}

// notifyError reports the first open or write failure once.
func (wk *recordWorker) notifyError(note string) {
	wk.mu.Lock()
	notify := wk.onError != nil && !wk.notified
	if notify {
		wk.notified = true
	}
	wk.mu.Unlock()
	if notify {
		go wk.onError(note)
	}
}

// enqueue appends one item without ever blocking on the writer. When the
// queue is at its bound the item is dropped and counted so the recorder can
// report the loss instead of silently losing content. It reports whether the
// item was accepted.
func (wk *recordWorker) enqueue(item recordWork) bool {
	wk.mu.Lock()
	defer wk.mu.Unlock()
	if wk.closing || wk.closed {
		return false
	}
	if len(wk.queue) >= wk.maxItems || (wk.bytes > 0 && wk.bytes+len(item.data) > wk.maxBytes) {
		switch item.kind {
		case recordWorkVideo:
			wk.droppedVideo++
		case recordWorkAudio:
			wk.droppedAudio++
		}
		return false
	}
	wk.appendQueueLocked(item)
	wk.bytes += len(item.data)
	wk.cond.Broadcast()
	return true
}

// requestClose queues the final MarkEnd hint and close after every item queued
// before it, then makes the worker refuse further work.
func (wk *recordWorker) requestClose(endMs int64, hasEnd bool) {
	wk.mu.Lock()
	if !wk.closing {
		wk.closing = true
		wk.appendQueueLocked(recordWork{kind: recordWorkClose, ts: endMs, hasEnd: hasEnd})
		wk.cond.Broadcast()
	}
	wk.mu.Unlock()
}

// wait blocks until the worker closed the file and exited.
func (wk *recordWorker) wait() {
	<-wk.done
}

// waitIdle blocks until the file is open and every queued item has been
// processed. Tests use it to observe a recording while it is open; producers
// never wait.
func (wk *recordWorker) waitIdle() {
	wk.mu.Lock()
	for !wk.closed && (!wk.opened || wk.busy || len(wk.queue) > 0) {
		wk.cond.Wait()
	}
	wk.mu.Unlock()
}

// result returns the closed file's stats and the first errors encountered.
func (wk *recordWorker) result() (stats record.Stats, openErr, writeErr, closeErr error) {
	wk.mu.Lock()
	defer wk.mu.Unlock()
	return wk.stats, wk.openErr, wk.writeErr, wk.closeErr
}

// activeBytes estimates how many bytes the recording has produced so far:
// what the writer reported after its last item plus the queued data not yet
// handed to it.
func (wk *recordWorker) activeBytes() uint64 {
	wk.mu.Lock()
	defer wk.mu.Unlock()
	return wk.written + uint64(wk.bytes)
}

// warning describes media dropped because the disk could not keep up, or "".
func (wk *recordWorker) warning() string {
	wk.mu.Lock()
	v, a := wk.droppedVideo, wk.droppedAudio
	wk.mu.Unlock()
	switch {
	case v > 0 && a > 0:
		return fmt.Sprintf("磁碟寫入速度不足，已略過 %d 個視訊畫面與 %d 個音訊區塊", v, a)
	case v > 0:
		return fmt.Sprintf("磁碟寫入速度不足，已略過 %d 個視訊畫面", v)
	case a > 0:
		return fmt.Sprintf("磁碟寫入速度不足，已略過 %d 個音訊區塊", a)
	}
	return ""
}
