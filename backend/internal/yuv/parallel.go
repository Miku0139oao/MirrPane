package yuv

import (
	"runtime"
	"sync"
)

// rowJob is one unit of work on the reused worker goroutines: a contiguous
// band of rows for ParallelRows, or the task indices [index, end) for
// Parallel.
type rowJob struct {
	fn     func(y0, y1 int)
	y0, y1 int
	task   func(i int)
	index  int
	end    int
	wg     *sync.WaitGroup
}

// rowWorkers keeps idle worker goroutines for ParallelRows and Parallel. Each
// worker owns a one-slot channel; a worker puts its channel back on the idle
// list after each job and blocks receiving the next one. Long-lived workers
// avoid spawning dozens of goroutines for every converted frame.
var rowWorkers struct {
	mu   sync.Mutex
	idle []chan rowJob
}

func takeRowWorker() chan rowJob {
	rowWorkers.mu.Lock()
	defer rowWorkers.mu.Unlock()
	n := len(rowWorkers.idle)
	if n == 0 {
		return nil
	}
	ch := rowWorkers.idle[n-1]
	rowWorkers.idle = rowWorkers.idle[:n-1]
	return ch
}

func rowWorkerLoop(ch chan rowJob) {
	for job := range ch {
		if job.task != nil {
			for i := job.index; i < job.end; i++ {
				job.task(i)
			}
		} else {
			job.fn(job.y0, job.y1)
		}
		job.wg.Done()
		// Drop the finished job's references before blocking, so a worker does
		// not keep the previous caller's buffers alive until the next job.
		job = rowJob{}
		rowWorkers.mu.Lock()
		rowWorkers.idle = append(rowWorkers.idle, ch)
		rowWorkers.mu.Unlock()
	}
}

// ParallelRows runs fn over contiguous row bands of [0, n), at most one band
// per CPU, and returns when every band has finished. Small inputs and a
// single CPU run inline on the calling goroutine. The worker goroutines are
// reused across calls.
func ParallelRows(n int, fn func(y0, y1 int)) {
	if n <= 0 {
		return
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > n {
		workers = n
	}
	if workers <= 1 {
		fn(0, n)
		return
	}
	per := (n + workers - 1) / workers
	bands := (n + per - 1) / per
	var wg sync.WaitGroup
	wg.Add(bands)
	for y0 := 0; y0 < n; y0 += per {
		y1 := min(y0+per, n)
		job := rowJob{fn: fn, y0: y0, y1: y1, wg: &wg}
		ch := takeRowWorker()
		if ch == nil {
			ch = make(chan rowJob, 1)
			go rowWorkerLoop(ch)
		}
		ch <- job
	}
	wg.Wait()
}

// Parallel runs fn(i) for every i in [0, n) on the reused worker goroutines and
// returns when every call has finished. Like ParallelRows it runs at most one
// task per CPU at a time, spreading the indices over contiguous ranges, so the
// worker pool stays bounded however large n is. Small inputs and a single CPU
// run inline on the calling goroutine.
func Parallel(n int, fn func(i int)) {
	if n <= 0 {
		return
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > n {
		workers = n
	}
	if workers <= 1 {
		for i := 0; i < n; i++ {
			fn(i)
		}
		return
	}
	per := (n + workers - 1) / workers
	var wg sync.WaitGroup
	wg.Add((n + per - 1) / per)
	for i := 0; i < n; i += per {
		job := rowJob{task: fn, index: i, end: min(i+per, n), wg: &wg}
		ch := takeRowWorker()
		if ch == nil {
			ch = make(chan rowJob, 1)
			go rowWorkerLoop(ch)
		}
		ch <- job
	}
	wg.Wait()
}
