package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/trace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictorNaniii/harnesskit-go/session"
)

// WorkerPool runs bounded concurrent background jobs and persists completion
// notices as durable steer entries on the target session branch.
type WorkerPool struct {
	sem chan struct{}
	wg  sync.WaitGroup
	cur atomic.Int32
	max atomic.Int32
}

// NewWorkerPool creates a WorkerPool allowing at most maxConcurrent active jobs.
func NewWorkerPool(maxConcurrent int) *WorkerPool {
	return &WorkerPool{
		sem: make(chan struct{}, max(1, maxConcurrent)),
	}
}

// Submit launches fn asynchronously when a slot is free, recovering any panic
// and durably enqueueing non-empty results or error diagnostics onto tree.
func (w *WorkerPool) Submit(
	ctx context.Context,
	tree *session.Tree,
	branch string,
	fn func(context.Context) (string, error),
) {
	if w == nil || fn == nil {
		return
	}
	w.wg.Go(func() {
		select {
		case w.sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-w.sem }()

		c := w.cur.Add(1)
		for {
			prev := w.max.Load()
			if c <= prev || w.max.CompareAndSwap(prev, c) {
				break
			}
		}
		defer w.cur.Add(-1)

		var msg string
		func() {
			defer func() {
				if r := recover(); r != nil {
					msg = fmt.Sprintf("background worker panic: %v", r)
				}
			}()
			out, err := fn(ctx)
			if err != nil {
				msg = fmt.Sprintf("background worker failed: %v", err)
				return
			}
			msg = out
		}()

		if msg != "" && tree != nil {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_, _ = tree.EnqueueSteer(persistCtx, branch, msg)
		}
	})
}

// Wait blocks until all submitted jobs finish and returns peak observed concurrency.
func (w *WorkerPool) Wait() int {
	if w == nil {
		return 0
	}
	w.wg.Wait()
	return int(w.max.Load())
}

// WriteFlightTrace dumps a runtime/trace.FlightRecorder buffer into w when enabled.
func WriteFlightTrace(fr *trace.FlightRecorder, w io.Writer) error {
	if fr == nil || w == nil {
		return errors.New("harness: nil flight recorder or writer")
	}
	if !fr.Enabled() {
		return errors.New("harness: flight recorder is not enabled")
	}
	_, err := fr.WriteTo(w)
	return err
}
