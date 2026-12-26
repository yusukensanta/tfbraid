package sqlite

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// unwritten is a place without a file, opened by a command that only reads
// and goes on without a log. Another process may make the log meanwhile, and
// what it reserves has to be seen: every read looks again, as it does in
// object storage. Every method is written out, and none comes from
// coord.NoLog, so that a new one of the interface cannot be forgotten here.
type unwritten struct {
	path string

	mu  sync.Mutex
	log *store // once there is one
}

var _ coord.Coordinator = (*unwritten)(nil)

// now returns the log if there is one by now, and else what reads as empty.
func (u *unwritten) now(ctx context.Context) (coord.Coordinator, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.log == nil {
		s, err := openToRead(ctx, u.path)
		if s == nil && errors.Is(err, coord.ErrNoLog) {
			return coord.NoLog{}, nil
		}
		if s == nil {
			return nil, err
		}
		u.log = s
	}
	return u.log, nil
}

func (u *unwritten) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.log == nil {
		return nil
	}
	return u.log.Close()
}

func (u *unwritten) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	c, err := u.now(ctx)
	if err != nil {
		return registry.Registry{}, "", err
	}
	return c.Load(ctx)
}

func (u *unwritten) DigestKey(ctx context.Context) ([]byte, error) {
	c, err := u.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.DigestKey(ctx)
}

func (u *unwritten) Events(ctx context.Context, txID string) ([]coord.Event, error) {
	c, err := u.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Events(ctx, txID)
}

func (u *unwritten) Journal(ctx context.Context, txID string) ([]coord.Numbered, error) {
	c, err := u.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Journal(ctx, txID)
}

func (u *unwritten) Writes(ctx context.Context, txID string) ([]coord.Write, error) {
	c, err := u.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Writes(ctx, txID)
}

func (u *unwritten) Verifications(ctx context.Context) ([]coord.Verification, error) {
	c, err := u.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Verifications(ctx)
}

func (u *unwritten) Attempts(ctx context.Context, since time.Time) ([]coord.Attempt, error) {
	c, err := u.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Attempts(ctx, since)
}

func (u *unwritten) Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error) {
	c, err := u.now(ctx)
	if err != nil {
		return nil, err
	}
	return c.Transactions(ctx, since)
}

func (u *unwritten) Transaction(ctx context.Context, txID string) (registry.Tx, error) {
	c, err := u.now(ctx)
	if err != nil {
		return registry.Tx{}, err
	}
	return c.Transaction(ctx, txID)
}

func (u *unwritten) Swap(context.Context, coord.Version, registry.Registry) error {
	return coord.ErrReadOnly
}

func (u *unwritten) Heartbeat(context.Context, string, int64, time.Time) error {
	return coord.ErrReadOnly
}

func (u *unwritten) AppendEvent(context.Context, string, coord.Event) error {
	return coord.ErrReadOnly
}

func (u *unwritten) RecordWrites(context.Context, string, int64, []coord.Write) error {
	return coord.ErrReadOnly
}

func (u *unwritten) RecordVerification(context.Context, coord.Verification) error {
	return coord.ErrReadOnly
}

func (u *unwritten) RecordAttempt(context.Context, coord.Attempt) error {
	return coord.ErrReadOnly
}
