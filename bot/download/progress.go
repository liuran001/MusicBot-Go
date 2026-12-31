package download

import "sync"

// backgroundProgress returns a ProgressFunc that never makes the transfer wait:
// progress usually edits a Telegram message, which takes a round trip and may
// queue for the rate limit. While one report is being handled only the newest
// other one is kept. finish delivers it, waits until progress is idle and
// raises a panic of progress in the caller; later reports are ignored.
func backgroundProgress(progress ProgressFunc) (report ProgressFunc, finish func()) {
	if progress == nil {
		return nil, func() {}
	}
	type sample struct{ written, total int64 }
	var (
		mu       sync.Mutex
		pending  *sample
		idle     chan struct{} // closed when the running goroutine ends; nil when none runs
		finished bool
		panicked any
	)
	run := func(done chan struct{}) {
		defer func() {
			if r := recover(); r != nil {
				mu.Lock()
				panicked, pending, finished, idle = r, nil, true, nil
				mu.Unlock()
			}
			close(done)
		}()
		for {
			mu.Lock()
			next := pending
			pending = nil
			if next == nil {
				idle = nil
				mu.Unlock()
				return
			}
			mu.Unlock()
			progress(next.written, next.total)
		}
	}
	report = func(written, total int64) {
		mu.Lock()
		defer mu.Unlock()
		if finished {
			return
		}
		pending = &sample{written, total}
		if idle == nil {
			idle = make(chan struct{})
			go run(idle)
		}
	}
	finish = func() {
		mu.Lock()
		finished = true
		wait := idle
		mu.Unlock()
		if wait != nil {
			<-wait
		}
		mu.Lock()
		defer mu.Unlock()
		if panicked != nil {
			panic(panicked)
		}
	}
	return report, finish
}
