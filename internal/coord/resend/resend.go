// Package resend sends a request to a store again where that can help. The
// clients of the coordinators in Google Cloud Storage and in Azure Blob
// Storage wait and give up by the same rule, which is here once.
package resend

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

const (
	// PerTry is how long one try of a request may take, with the wait for a
	// token, and Patience for how long after the first one another is begun.
	// So a request ends after 106 seconds at the latest, or before that with
	// its context. A call of the coordinator can make several: the renewal of
	// a lease has a deadline of its own (package tx).
	PerTry   = 30 * time.Second
	Patience = time.Minute
)

// Waits are what a request waits for before it is sent again, at most.
var Waits = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 16 * time.Second}

// Sleep waits for d, or for the end of ctx, which is its error.
func Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Do calls once, which sends a request and says whether another try can
// help, until it succeeds, says that none can, was called once for the first
// try and once after each of Waits, or began Patience ago, or until ctx ends.
// It returns what the last call returned.
//
// Before another try it calls idle, for the connections that can be as dead
// as the one that failed, and waits with sleep: for a time at random between
// half of the wait and all of it, so that processes that got in each other's
// way do not again. If sleep is stopped, the error has both: why the request
// failed, and that no time was left.
func Do[A any](ctx context.Context, idle func(), sleep func(context.Context, time.Duration) error, once func() (got A, again bool, err error)) (A, error) {
	began := time.Now()
	for try := 0; ; try++ {
		got, again, err := once()
		if err == nil || !again || try == len(Waits) || ctx.Err() != nil || time.Since(began) > Patience {
			return got, err
		}
		idle()
		if stopped := sleep(ctx, Waits[try]/2+rand.N(Waits[try]/2)); stopped != nil {
			return got, errtext.Errorf("%w; and no time is left for another try: %w", err, stopped)
		}
	}
}
