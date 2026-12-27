package tokens

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var ctx = context.Background()

func TestTokensAreRenewedEarly(t *testing.T) {
	ending := func(name string, in time.Duration) Token {
		return Token{Header: name, End: time.Now().Add(in)}
	}
	answers := make(chan any)
	var fetches atomic.Int32
	tk := &Cache{Stuck: time.Hour, current: ending("old", early-time.Second), Fetch: func() (Token, error) {
		fetches.Add(1)
		switch a := (<-answers).(type) {
		case error:
			return Token{}, a
		case Token:
			return a, nil
		}
		return Token{}, nil
	}}
	is := func(want string) {
		t.Helper()
		if got, err := tk.Get(ctx); err != nil || got != want {
			t.Errorf("%s, %v; want %s", got, err, want)
		}
	}
	finish := func(a any) {
		tk.mu.Lock()
		run := tk.running
		tk.mu.Unlock()
		answers <- a
		<-run.done
	}
	is("old") // while the next one is fetched
	is("old")
	finish(errors.New("a server that does not answer"))
	is("old") // and nobody hears of the failure
	if n := fetches.Load(); n != 1 {
		t.Errorf("%d fetches", n)
	}
	tk.running.began = tk.running.began.Add(-2 * between)
	is("old")
	finish(ending("new", time.Hour))
	is("new")
	if n := fetches.Load(); n != 2 {
		t.Errorf("%d fetches", n)
	}
	// One that is about to end is not used: the request waits.
	tk.current = ending("new", late-time.Second)
	go func() { answers <- ending("newer", time.Hour) }()
	is("newer")
	// One that is given with no time left is an error, and not used.
	tk.current = Token{}
	go func() { answers <- ending("ended", -time.Second) }()
	if _, err := tk.Get(ctx); err == nil || !strings.Contains(err.Error(), "clock") {
		t.Error(err)
	}
	// A fetch that hangs is given up for another.
	tk.Stuck, tk.current = time.Nanosecond, Token{}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := tk.Get(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	before := fetches.Load()
	short, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	tk.Get(short)
	if fetches.Load() == before {
		t.Error("no other fetch was begun")
	}
	answers <- ending("a", time.Hour)
	answers <- ending("b", time.Hour)
}
