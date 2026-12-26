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
)

type recordWorkKind uint8

const (
	recordWorkVideo recordWorkKind = iota
	recordWorkAudio
	recordWorkTick
	recordWorkClose
)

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
	path      string
	video     *record.VideoSpec
	withAudio bool
	maxItems  int
	maxBytes  int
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

func newRecordWorker(path string, video *record.VideoSpec, withAudio bool, maxItems, maxBytes int, hook func(recordWork), closeHook func(), onError func(string)) *recordWorker {
	if maxItems <= 0 {
		maxItems = recordQueueMaxItems
	}
	if maxBytes <= 0 {
		maxBytes = recordQueueMaxBytes
	}
	wk := &recordWorker{
		path:      path,
		video:     video,
		withAudio: withAudio,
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

// run opens the recording file (off the recorder's mutex) and then applies the
// queued items in order until the close request is reached.
func (wk *recordWorker) run() {
	defer close(wk.done)
	w, err := record.NewWriter(wk.path, wk.video, wk.withAudio)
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
		item := wk.queue[0]
		wk.queue = wk.queue[1:]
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
				if item.hasEnd {
					w.MarkEnd(item.ts)
				}
				stats, closeErr = w.Close()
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
				opErr = w.AddAudio(item.ts, item.data)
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
	wk.queue = append(wk.queue, item)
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
		wk.queue = append(wk.queue, recordWork{kind: recordWorkClose, ts: endMs, hasEnd: hasEnd})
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
