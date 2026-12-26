package coord

import (
	"context"
	"fmt"
	"time"

	"github.com/yusukensanta/tfbraid/internal/registry"
)

// NoLog is how a place reads where nothing was ever recorded, at one moment:
// as empty. Every call that would write returns ErrReadOnly. It never looks
// again, so an implementation asks for each read whether it still holds.
type NoLog struct{}

var _ Coordinator = NoLog{}

func (NoLog) Load(context.Context) (registry.Registry, Version, error) {
	return registry.New(), "", nil
}
func (NoLog) Swap(context.Context, Version, registry.Registry) error { return ErrReadOnly }
func (NoLog) Heartbeat(context.Context, string, int64, time.Time) error {
	return ErrReadOnly
}
func (NoLog) DigestKey(context.Context) ([]byte, error)             { return nil, ErrReadOnly }
func (NoLog) AppendEvent(context.Context, string, Event) error      { return ErrReadOnly }
func (NoLog) Events(context.Context, string) ([]Event, error)       { return nil, nil }
func (NoLog) Journal(context.Context, string) ([]Numbered, error)   { return nil, nil }
func (NoLog) Writes(context.Context, string) ([]Write, error)       { return nil, nil }
func (NoLog) Verifications(context.Context) ([]Verification, error) { return nil, nil }
func (NoLog) RecordWrites(context.Context, string, int64, []Write) error {
	return ErrReadOnly
}
func (NoLog) RecordVerification(context.Context, Verification) error { return ErrReadOnly }
func (NoLog) RecordAttempt(context.Context, Attempt) error           { return ErrReadOnly }
func (NoLog) Attempts(context.Context, time.Time) ([]Attempt, error) { return nil, nil }
func (NoLog) Transactions(context.Context, time.Time) ([]registry.Tx, error) {
	return nil, nil
}
func (NoLog) Transaction(_ context.Context, id string) (registry.Tx, error) {
	return registry.Tx{}, fmt.Errorf("transaction %s: %w", id, registry.ErrNotFound)
}
func (NoLog) Close() error { return nil }
