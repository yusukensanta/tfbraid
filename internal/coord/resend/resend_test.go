package resend

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

var errFailed = errors.New("the request failed")

func noWait(ctx context.Context, _ time.Duration) error { return ctx.Err() }

// Do sends again only where another try can help, at most once after each
// wait, and returns what the last try returned.
func TestDo(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		passes int // how many tries fail in a way that can pass
		final  bool
		tries  int
		err    error
	}{
		"the first try works":          {passes: 0, tries: 1},
		"the third try works":          {passes: 2, tries: 3},
		"the last try works":           {passes: len(Waits), tries: len(Waits) + 1},
		"no try works":                 {passes: len(Waits) + 5, tries: len(Waits) + 1, err: errFailed},
		"a failure that does not pass": {passes: 1, final: true, tries: 2, err: errFailed},
	} {
		tries, idle := 0, 0
		var waited []time.Duration
		got, err := Do(ctx, func() { idle++ }, func(_ context.Context, d time.Duration) error {
			waited = append(waited, d)
			return nil
		}, func() (int, bool, error) {
			tries++
			switch {
			case tries <= tt.passes:
				return tries, true, errFailed
			case tt.final:
				return tries, false, errFailed
			}
			return tries, false, nil
		})
		if tries != tt.tries || got != tries || !errors.Is(err, tt.err) || (tt.err == nil) != (err == nil) {
			t.Errorf("%s: %d tries, the answer of try %d, %v", name, tries, got, err)
		}
		// Before every try but the first: the connections are let go, and
		// the wait is between half of its limit and all of it.
		if idle != tries-1 || len(waited) != tries-1 {
			t.Errorf("%s: %d tries, %d waits, idle %d times", name, tries, len(waited), idle)
		}
		for i, d := range waited {
			if d < Waits[i]/2 || d >= Waits[i] {
				t.Errorf("%s: wait %d was %s, with the limit %s", name, i, d, Waits[i])
			}
		}
	}
	if longest := Patience + Waits[len(Waits)-1] + PerTry; longest != 106*time.Second {
		t.Errorf("a request can take %s", longest)
	}
}

// A context that ends stops the tries: at once after a try, and in the wait
// with an error that has both reasons, for the log and for a report.
func TestDoStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tries := 0
	_, err := Do(ctx, func() {}, noWait, func() (int, bool, error) {
		tries++
		cancel()
		return 0, true, errFailed
	})
	if tries != 1 || err != errFailed {
		t.Errorf("%d tries, %v", tries, err)
	}

	tries = 0
	stopped := errors.New("stopped")
	_, err = Do(context.Background(), func() {}, func(context.Context, time.Duration) error { return stopped }, func() (int, bool, error) {
		tries++
		return 0, true, errFailed
	})
	if tries != 1 || !errors.Is(err, errFailed) || !errors.Is(err, stopped) ||
		err.Error() != "the request failed; and no time is left for another try: stopped" || !strings.Contains(errtext.Public(err), "no time is left for another try") {
		t.Errorf("%d tries, %v", tries, err)
	}

	// Sleep ends with its context, and with the time.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Sleep(ended, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("Sleep in a context that has ended: %v", err)
	}
	if err := Sleep(context.Background(), time.Millisecond); err != nil {
		t.Errorf("Sleep: %v", err)
	}
}
