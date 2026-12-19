package builder

import (
	"context"
	"io"
	"slices"
	"sync"
	"time"
)

// Event reports elapsed wall time without exposing command arguments or secrets.
type Event struct {
	Stage    int           `json:"stage"`
	Line     int           `json:"line"`
	Op       string        `json:"op"`
	Phase    string        `json:"phase"`
	Duration time.Duration `json:"duration_ns"`
	Cached   bool          `json:"cached,omitempty"`
}

type stageWriter struct {
	log    func(int, string, []byte)
	stage  int
	stream string
}

func (w stageWriter) Write(p []byte) (int, error) { w.log(w.stage, w.stream, p); return len(p), nil }

type lockedWriter struct {
	mu  *sync.Mutex
	dst io.Writer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dst.Write(p)
}

func (opt *Options) synchronize() {
	mu := new(sync.Mutex)
	if opt.Stdout != nil {
		opt.Stdout = lockedWriter{mu, opt.Stdout}
	}
	if opt.Stderr != nil {
		opt.Stderr = lockedWriter{mu, opt.Stderr}
	}
	if log := opt.StageLog; log != nil {
		opt.StageLog = func(stage int, stream string, p []byte) { mu.Lock(); defer mu.Unlock(); log(stage, stream, p) }
	}
	if report := opt.Progress; report != nil {
		opt.Progress = func(e Event) { mu.Lock(); defer mu.Unlock(); report(e) }
	}
}

// Only ready stages occupy a worker. Retire a stage after its last consumer
// finishes, regardless of the order in which sibling stages complete.
func schedule(ctx context.Context, jobs int, deps [][]int, active []bool, execute func(context.Context, int) error, release func(int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	waiting := make([]int, len(deps))
	users := make([][]int, len(deps))
	remaining := make([]int, len(deps))
	var ready []int
	for i, inputs := range deps {
		if !active[i] {
			continue
		}
		waiting[i] = len(inputs)
		if len(inputs) == 0 {
			ready = append(ready, i)
		}
		for _, j := range inputs {
			users[j] = append(users[j], i)
			remaining[j]++
		}
	}
	type result struct {
		i   int
		err error
	}
	done := make(chan result)
	running := 0
	var failure error
	for len(ready) > 0 || running > 0 {
		for failure == nil && running < jobs && len(ready) > 0 {
			i := ready[0]
			ready = ready[1:]
			running++
			go func() { done <- result{i, execute(ctx, i)} }()
		}
		if running == 0 {
			break
		}
		r := <-done
		running--
		if failure != nil {
			continue
		}
		if r.err != nil {
			failure = r.err
			cancel()
			continue
		}
		for _, j := range deps[r.i] {
			remaining[j]--
			if remaining[j] == 0 {
				if err := release(j); err != nil {
					failure = err
					cancel()
					break
				}
			}
		}
		for _, j := range users[r.i] {
			waiting[j]--
			if waiting[j] == 0 {
				ready = append(ready, j)
			}
		}
		slices.Sort(ready)
	}
	if failure != nil {
		return failure
	}
	return ctx.Err()
}
