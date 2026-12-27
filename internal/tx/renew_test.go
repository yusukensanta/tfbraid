package tx

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	s3coord "github.com/yusukensanta/tfbraid/internal/coord/s3"
	"github.com/yusukensanta/tfbraid/internal/coord/s3/s3test"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// patient is a coordinator whose store does not answer the first renewal.
type patient struct {
	coord.Coordinator
	mu    sync.Mutex
	began []time.Time
	ended []time.Duration
	done  chan struct{}
}

func (p *patient) Heartbeat(ctx context.Context, _ string, _ int64, _ time.Time) error {
	began := time.Now()
	p.mu.Lock()
	p.began = append(p.began, began)
	n := len(p.began)
	p.mu.Unlock()
	if n == 1 {
		<-ctx.Done() // the test runs into its own limit if that never comes
		p.mu.Lock()
		p.ended = append(p.ended, time.Since(began))
		p.mu.Unlock()
		return ctx.Err()
	}
	if n == 2 {
		close(p.done)
	}
	return nil
}

// A renewal that gets no answer ends in time for another one before the lease
// does, whichever the coordinator is.
func TestARenewalLeavesTimeForAnother(t *testing.T) {
	const lease = 1500 * time.Millisecond
	c := &patient{done: make(chan struct{})}
	opt := ApplyOptions{PlanOptions: PlanOptions{Coordinator: c}, Registry: registry.Options{Lease: lease}}
	opt.Log = t.Output()
	h := &holder{opt: opt, id: "A", epoch: 1}
	start := time.Now()
	stop := h.keepAlive()
	defer stop()
	select {
	case <-c.done:
	case <-time.After(10 * lease):
		t.Fatal("there was no second renewal")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended[0] > lease/3+lease/6 || c.began[1].Sub(start) >= lease {
		t.Errorf("the first took %s, and the second began after %s of a lease of %s", c.ended[0], c.began[1].Sub(start), lease)
	}
}

// With S3, a renewal asks the store for the same as ever.
func TestARenewalInS3(t *testing.T) {
	ctx := t.Context()
	store := s3test.New(t)
	store.May = func(string, string, string) bool { return true }
	keys := store.NewKeys("tfbraid")
	client := s3.New(s3.Options{BaseEndpoint: aws.String(store.URL), UsePathStyle: true, Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(keys.ID, keys.Secret, keys.Token)})
	c, err := s3coord.Open(ctx, client, "bucket", "p")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := coordtest.Reserve(ctx, c, coordtest.Tx("A", "t.a"), now); err != nil {
		t.Fatal(err)
	}
	asked := func(renew func() error) (out []string) {
		t.Helper()
		store.Take()
		if err := renew(); err != nil {
			t.Fatal(err)
		}
		for _, r := range store.Take() {
			out = append(out, r.Op+" "+r.Object)
		}
		return out
	}
	opt := ApplyOptions{PlanOptions: PlanOptions{Coordinator: c}, Registry: registry.DefaultOptions()}
	h := &holder{opt: opt, id: "A", epoch: 1}
	want := []string{"GET bucket/p/registry.json", "GET bucket/p/tx/A/lease.json", "PUT bucket/p/tx/A/lease.json"}
	if got := asked(func() error { return h.renew(ctx) }); !slices.Equal(got, want) {
		t.Errorf("a renewal: %v", got)
	}
	if got := asked(func() error { return c.Heartbeat(ctx, "A", 1, now.Add(time.Hour)) }); !slices.Equal(got, want) {
		t.Errorf("without a deadline: %v", got)
	}
	// It is still told when it has lost the lease.
	h.epoch = 2
	if err := h.renew(ctx); !errors.Is(err, coord.ErrStaleEpoch) {
		t.Error(err)
	}
}
