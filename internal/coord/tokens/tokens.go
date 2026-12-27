// Package tokens keeps the token with which a coordinator in object storage
// signs its requests, and renews it before it ends.
package tokens

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	// early is how long before its end a token is renewed, while requests go
	// on with it. So a failure to renew it has that long to pass.
	early = 5 * time.Minute
	// late is how long before its end a token is no longer used.
	late = 10 * time.Second
	// between is the time from one try to renew a token early to the next.
	between = 15 * time.Second
)

// Token is what a server gave, for a time.
type Token struct {
	// Header is the value of the header Authorization.
	Header string
	// End is when it ends, or zero if it does not.
	End time.Time
}

// Cache has the token of a client. The sources of package oauth2 fetch one
// under a lock and with the context that they were made with, so a request
// could neither give up nor be told to. Here one fetch runs at a time, beside
// the requests, and each waits for it as long as its own context lets it.
type Cache struct {
	// Fetch gets a new token, and never one that it has kept.
	Fetch func() (Token, error)
	// Stuck is how long a fetch may take before another one is begun.
	Stuck time.Duration

	mu      sync.Mutex
	current Token // without a Header if there is none
	running *fetching
}

type fetching struct {
	began time.Time
	done  chan struct{}
	err   error // once done is closed
}

func (t *Cache) lasts(d time.Duration) bool {
	return t.current.Header != "" && (t.current.End.IsZero() || time.Until(t.current.End) > d)
}

// Get returns the header Authorization of a token that can be used now.
func (t *Cache) Get(ctx context.Context) (string, error) {
	t.mu.Lock()
	run := t.running
	if !t.lasts(early) {
		usable := t.lasts(late)
		over := run != nil && isDone(run)
		if since := time.Since(began(run)); run == nil || over && (!usable || since > between) || !over && since > t.Stuck {
			run = &fetching{began: time.Now(), done: make(chan struct{})}
			t.running = run
			go t.renew(run)
		}
	}
	if t.lasts(late) {
		defer t.mu.Unlock()
		return t.current.Header, nil
	}
	t.mu.Unlock()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-run.done:
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lasts(late) {
		return t.current.Header, nil
	}
	if run.err != nil {
		return "", run.err
	}
	return "", errors.New("the token that was given has ended already: is the clock of this machine right?")
}

func isDone(f *fetching) bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

func began(f *fetching) time.Time {
	if f == nil {
		return time.Time{}
	}
	return f.began
}

func (t *Cache) renew(run *fetching) {
	token, err := t.Fetch()
	t.mu.Lock()
	defer t.mu.Unlock()
	// One that was given up can come after its successor, with less time left.
	if err == nil && (t.current.Header == "" || token.End.IsZero() || token.End.After(t.current.End)) {
		t.current = token
	}
	run.err = err
	close(run.done)
}
