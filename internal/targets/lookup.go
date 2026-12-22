package targets

import "context"

// lookup is a filesystem query that may never return. Queries against a dead mount cannot be
// cancelled, so they run on their own goroutine and are waited on for a limited time.
type lookup[T any] struct {
	done     chan struct{}
	value    T
	timedOut bool
}

// begin starts fn, or returns the lookup already pending for key. Reusing it keeps a dead mount from
// leaking a thread on every refresh, and lets a merely slow answer be used by the next one.
func begin[T any](pending map[string]*lookup[T], key string, fn func() T) *lookup[T] {
	if l, ok := pending[key]; ok {
		return l
	}
	l := &lookup[T]{done: make(chan struct{})}
	pending[key] = l
	go func() {
		l.value = fn()
		close(l.done)
	}()
	return l
}

// wait returns the value, or false if it has not arrived by the deadline. A lookup that already
// timed out in an earlier pass is not waited on again.
func (l *lookup[T]) wait(deadline context.Context) (T, bool) {
	if !l.timedOut {
		select {
		case <-l.done:
		case <-deadline.Done():
		}
	}
	select {
	case <-l.done:
		return l.value, true
	default:
		l.timedOut = true
		var zero T
		return zero, false
	}
}
