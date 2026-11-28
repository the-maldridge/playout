package media

import (
	"context"
	"sync"
)

// Worker runs jobs one at a time, in the order they were queued. One at a
// time is deliberate: a transcode already uses every core.
type Worker struct {
	p    *Processor
	mu   sync.Mutex
	jobs []Job
	wake chan struct{}
	idle *sync.Cond
	busy bool
}

// NewWorker returns a worker for p. Call Run to start it.
func NewWorker(p *Processor) *Worker {
	w := &Worker{p: p, wake: make(chan struct{}, 1)}
	w.idle = sync.NewCond(&w.mu)
	return w
}

// Enqueue adds jobs. It never blocks.
func (w *Worker) Enqueue(jobs ...Job) {
	w.mu.Lock()
	w.jobs = append(w.jobs, jobs...)
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run processes jobs until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	for {
		job, ok := w.next()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-w.wake:
				continue
			}
		}
		if err := w.p.Process(ctx, job); err != nil && ctx.Err() == nil {
			w.p.log.Error("could not record media processing outcome", "asset", job.AssetID, "error", err)
		}
		w.done()
		if ctx.Err() != nil {
			return
		}
	}
}

func (w *Worker) next() (Job, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.jobs) == 0 {
		return Job{}, false
	}
	j := w.jobs[0]
	w.jobs = w.jobs[1:]
	w.busy = true
	return j, true
}

func (w *Worker) done() {
	w.mu.Lock()
	w.busy = false
	if len(w.jobs) == 0 {
		w.idle.Broadcast()
	}
	w.mu.Unlock()
}

// Wait blocks until the queue is empty and nothing is processing. Tests use
// it; it must not be called after Run has returned with jobs queued.
func (w *Worker) Wait() {
	w.mu.Lock()
	for w.busy || len(w.jobs) > 0 {
		w.idle.Wait()
	}
	w.mu.Unlock()
}
