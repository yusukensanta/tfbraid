package postgres

import (
	"context"
	"sync"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// reader is a log that was opened only to read. Its tables may not be there
// yet: then it reads as empty, and every read looks again, because another
// process may make them meanwhile, and what it reserves has to be seen. Every
// method is written out, and none comes from coord.NoLog, so that a new one
// of the interface cannot be forgotten here.
type reader struct {
	log *store

	mu    sync.Mutex
	found bool // the tables are there
}

var _ coord.Coordinator = (*reader)(nil)

// now returns the log if its tables are there by now, and else what reads as
// empty.
func (r *reader) now(ctx context.Context) (coord.Coordinator, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.found {
		read, cancel := r.log.read(ctx, "open the log in Postgres")
		defer cancel()
		_, found, err := version(read)
		if err != nil {
			return nil, err
		}
		if !found {
			return coord.NoLog{}, nil
		}
		r.found = true
	}
	return r.log, nil
}

func (r *reader) Close() error { return r.log.Close() }

func (r *reader) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	c, err := r.now(ctx)
	if err != nil {
		return registry.Registry{}, "", err
	}
	return c.Load(ctx)
}

func (r *reader) DigestKey(ctx context.Context) ([]byte, error) {
	c, err := r.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.DigestKey(ctx)
}

func (r *reader) Events(ctx context.Context, txID string) ([]coord.Event, error) {
	c, err := r.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Events(ctx, txID)
}

func (r *reader) Journal(ctx context.Context, txID string) ([]coord.Numbered, error) {
	c, err := r.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Journal(ctx, txID)
}

func (r *reader) Writes(ctx context.Context, txID string) ([]coord.Write, error) {
	c, err := r.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Writes(ctx, txID)
}

func (r *reader) Verifications(ctx context.Context) ([]coord.Verification, error) {
	c, err := r.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Verifications(ctx)
}

func (r *reader) Attempts(ctx context.Context, since time.Time) ([]coord.Attempt, error) {
	c, err := r.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Attempts(ctx, since)
}

func (r *reader) Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error) {
	c, err := r.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Transactions(ctx, since)
}

func (r *reader) Transaction(ctx context.Context, txID string) (registry.Tx, error) {
	c, err := r.now(ctx)
	if err != nil {
		return registry.Tx{}, err
	}
	return c.Transaction(ctx, txID)
}

func (r *reader) Swap(context.Context, coord.Version, registry.Registry) error {
	return coord.ErrReadOnly
}

func (r *reader) Heartbeat(context.Context, string, int64, time.Time) error {
	return coord.ErrReadOnly
}

func (r *reader) AppendEvent(context.Context, string, coord.Event) error {
	return coord.ErrReadOnly
}

func (r *reader) RecordWrites(context.Context, string, int64, []coord.Write) error {
	return coord.ErrReadOnly
}

func (r *reader) RecordVerification(context.Context, coord.Verification) error {
	return coord.ErrReadOnly
}

func (r *reader) RecordAttempt(context.Context, coord.Attempt) error {
	return coord.ErrReadOnly
}
