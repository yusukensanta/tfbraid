// Package object is the coordinator for processes that share nothing but a
// bucket, such as CI jobs: everything but the requests, which a Backend makes.
// It needs a store with conditional writes and strongly consistent reads.
//
// Objects under the prefix (DESIGN.md 13.6):
//
//	registry.json              every decision; replaced with a condition only
//	probe.json                 written once, see probe
//	digest-key.json            written once, see DigestKey
//	tx/<id>/lease.json         renewed without touching the registry
//	tx/<id>/events/<n>.json    journal, one object per event
//	tx/<id>/record.json        final state of a transaction the registry forgot
//	records/<time>-<id>.json   says that there is such a record, see IndexKey
//	tx/<id>/writes-<epoch>.json  what the transaction writes, replaced as a whole
//	verifications/<seq>.json   written once per log position by reconciliation
//	attempts/<id>.json         written once per run, when it ends
package object

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

const (
	// KeepWrites is how many swaps may follow ours before we can no longer
	// tell that it succeeded.
	KeepWrites = 64
	// parallel limits concurrent requests for small objects.
	parallel = 16
	// maxBusy is how often a write is attempted while others get in the way.
	maxBusy = 20
)

// Backend makes the requests for the objects of one coordinator. Keys are those
// of the list above, without the prefix. An error says what a report may have
// of it (package errtext), and is, for errors.Is, one of the kinds below where
// the store said so.
type Backend interface {
	// Get returns an object and its version, which is never empty. The error is
	// ErrMissing if there is no such object, and another one if there is no
	// such bucket.
	Get(ctx context.Context, key string) (body []byte, version string, err error)
	// Put stores an object of JSON, whole or not at all, if the condition is
	// true. It may send the request again where the answer was lost. So after
	// ErrCondition the object can be the one of this call.
	Put(ctx context.Context, key string, body []byte, when Condition) error
	// List calls visit for every object that starts with prefix. With after,
	// the store may skip the keys up to that one, which only saves time. The
	// order is not promised.
	List(ctx context.Context, prefix, after string, visit func(Listed)) error
	// Any reports whether an object starts with prefix, with one request.
	Any(ctx context.Context, prefix string) (bool, error)
	// About says how the store is called and what its conditions are.
	About() About
}

// Condition is what a Put asks for: exactly one of that the object does not
// exist, that it has this version, and nothing. A Backend calls Check and sends
// nothing if it fails, so a version that is empty by mistake, as is the zero
// value, never makes a write without a condition.
type Condition struct {
	Absent  bool
	Version string
	Always  bool // whatever is there
}

// Check says why a condition cannot be asked for.
func (c Condition) Check() error {
	set := 0
	for _, is := range []bool{c.Absent, c.Version != "", c.Always} {
		if is {
			set++
		}
	}
	if set != 1 {
		return errors.New("a write needs one condition, or the word that it has none")
	}
	return nil
}

// Listed is an object that a listing shows.
type Listed struct {
	Key string
	// Modified is when its content was stored, by the clock of the store, or
	// nil if the store did not say.
	Modified *time.Time
}

// About is what differs in what is said of a store and asked of it.
type About struct {
	Place string // the address of the coordinator
	// Never is a version in the form of the store that no object has.
	Never string
	// Absent and Version are the words of the store for the two conditions.
	Absent, Version string
}

// The kinds of errors that a Backend tells apart.
var (
	ErrMissing = errors.New("object does not exist")
	// ErrCondition means that a conditional write was refused. If the backend
	// sent it more than once, an earlier attempt may still have succeeded.
	ErrCondition = errors.New("write condition failed")
	// ErrBusy means that another write got in the way: nothing was stored, and
	// the condition may still be true.
	ErrBusy = errors.New("another write is in the way")
	// ErrDenied means that the store said that this is not allowed.
	ErrDenied = errors.New("not allowed")
)

// As returns err as one of a kind. Its text stays what it was.
func As(kind, err error) error { return &ofKind{err, kind} }

type ofKind struct {
	error
	kind error
}

func (e *ofKind) Is(target error) bool { return target == e.kind }
func (e *ofKind) Unwrap() error        { return e.error }

// Store is a coordinator on a Backend.
type Store struct {
	backend Backend

	readOnly bool
	makesKey bool // DigestKey may create the key although readOnly
	// unwritten says that the place had neither a registry nor a probe when it
	// was opened to be read: a registry that is missing reads as empty then.
	unwritten bool

	logf func(format string, args ...any)

	mu       sync.Mutex
	journals map[string]int // number of the last event, for transactions known to exist
}

// Option is a setting of a coordinator.
type Option func(*Store)

// Log makes the coordinator say what costs time and does not change an answer.
func Log(logf func(format string, args ...any)) Option {
	return func(s *Store) { s.logf = logf }
}

func (s *Store) set(options []Option) {
	s.logf = func(string, ...any) {}
	for _, o := range options {
		o(s)
	}
}

var _ coord.Coordinator = (*Store)(nil)

// Envelope is the content of registry.json.
type Envelope struct {
	// Writes are the IDs of the latest swaps. They show whether a swap whose
	// response was lost succeeded. They also make every body, and with it
	// every version that is made from the content, unique, so an old version can never match again.
	Writes []string `json:"writes"`
	// Index says whether records/ names every transaction that the registry
	// has forgotten: IndexComplete if it does, the token of a process that is
	// completing it, or nothing if nobody knows. A tfbraid from before the
	// index does not write the field, so its swap, which may forget a
	// transaction without an entry, takes the word back in the same write.
	Index    string            `json:"index,omitempty"`
	Registry registry.Registry `json:"registry"`
}

// IndexComplete is the Index of a registry whose forgotten transactions all
// have an entry under records/. No token is this word.
const IndexComplete = "complete"

// Entry is the content of an event object.
type Entry struct {
	Write string `json:"write"` // tells our event from one with the same content
	coord.Event
}

// Open opens the coordinator and creates it if needed. It fails if the store
// does not honor conditional writes.
func Open(ctx context.Context, b Backend, options ...Option) (*Store, error) {
	s := &Store{backend: b, journals: map[string]int{}}
	s.set(options)
	err := s.init(ctx)
	if err == nil {
		err = s.probe(ctx)
	}
	if err != nil {
		return nil, s.opening(err)
	}
	return s, nil
}

// OpenReadOnly opens the coordinator for a command that only reads, such as
// a plan (DESIGN.md 13.6, 13.10). It sends no write. Nothing shows whether the
// store honors conditional writes; processes that write find that out.
//
// Whether there is a log to read is told by what the store has: a registry
// that is missing where probe.json says that the place was written was
// deleted, and that is an error, because the reservations went with it. Where
// neither is there, nothing was ever written, and the error is coord.ErrNoLog.
// The coordinator is returned with that error all the same, for a command
// that goes on without a log: it reads as empty until a command that writes
// has created the registry.
func OpenReadOnly(ctx context.Context, b Backend, options ...Option) (*Store, error) {
	s := &Store{backend: b, readOnly: true}
	s.set(options)
	err := s.look(ctx)
	if errors.Is(err, coord.ErrNoLog) {
		s.unwritten = true
		return s, s.opening(err)
	}
	if err != nil {
		return nil, s.opening(err)
	}
	return s, nil
}

// opening is the error of a coordinator that cannot be opened. Its place can
// follow from the backend of a commit.
func (s *Store) opening(err error) error {
	return errtext.Errorf("open %s: %w", errtext.Name(s.backend.About().Place), err)
}

// OpenForPlan is OpenReadOnly with the one write that a plan is allowed
// (DESIGN.md 13.6): DigestKey creates the key for digests if there is none and
// the role may, because without it there is nothing to approve before
// something was applied.
func OpenForPlan(ctx context.Context, b Backend, options ...Option) (*Store, error) {
	s, err := OpenReadOnly(ctx, b, options...)
	if s != nil {
		s.makesKey = true
	}
	return s, err
}

// look tells a place that has a registry from one that lost it and from one
// that never had any, without a write.
func (s *Store) look(ctx context.Context) error {
	_, _, err := s.get(ctx, "registry.json")
	if !errors.Is(err, ErrMissing) {
		return err
	}
	// The probe is only written after the registry.
	_, _, err = s.get(ctx, probeKey)
	if errors.Is(err, ErrMissing) {
		return coord.ErrNoLog
	}
	if err != nil {
		return err
	}
	// Look again: another process may have created both in the meantime.
	if _, _, err = s.get(ctx, "registry.json"); errors.Is(err, ErrMissing) {
		return errDeleted
	}
	return err
}

var errDeleted = errors.New("registry.json was deleted; restore it, or delete " + probeKey +
	" to start empty when no transaction is active")

const (
	probeKey      = "probe.json"
	DigestKeyName = "digest-key.json"
)

func (s *Store) init(ctx context.Context) error {
	// If the probe exists without the registry, the registry was deleted.
	// Starting empty would forget who holds what.
	if err := s.look(ctx); !errors.Is(err, coord.ErrNoLog) {
		return err
	}
	// Without a transaction there is no record, and the index of the records
	// is complete. But a registry that was lost and started empty again
	// (errDeleted) leaves its records behind, and they may have no entry.
	index := ""
	if old, err := s.backend.Any(ctx, "tx/"); err == nil && !old {
		index = IndexComplete
	}
	err := s.Put(ctx, "registry.json", Envelope{Writes: []string{rand.Text()}, Index: index, Registry: registry.New()}, "")
	if errors.Is(err, ErrCondition) {
		return nil // another process created it
	}
	return err
}

// probe checks that the store refuses writes whose condition is false. Some
// compatible stores ignore the condition, which would let two transactions
// hold the same footprint. It cannot show that checking and writing are atomic.
func (s *Store) probe(ctx context.Context) error {
	about := s.backend.About()
	content := map[string]string{"purpose": "checks that this store honors conditional writes"}
	err := s.Put(ctx, probeKey, content, "")
	if err == nil {
		err = s.Put(ctx, probeKey, content, "")
	}
	if err == nil {
		return fmt.Errorf("this store ignores %s and cannot be used", about.Absent)
	}
	if !errors.Is(err, ErrCondition) {
		return err
	}
	err = s.Put(ctx, probeKey, content, about.Never)
	if err == nil {
		return fmt.Errorf("this store ignores %s and cannot be used", about.Version)
	}
	if !errors.Is(err, ErrCondition) {
		return err
	}
	return nil
}

func (s *Store) Close() error { return nil }

func (s *Store) get(ctx context.Context, key string) ([]byte, string, error) {
	body, version, err := s.backend.Get(ctx, key)
	if errors.Is(err, ErrMissing) {
		return nil, "", errtext.Errorf("%s: %w", KeyText(key), ErrMissing)
	}
	return body, version, err
}

func (s *Store) GetJSON(ctx context.Context, key string, v any) (version string, err error) {
	body, version, err := s.get(ctx, key)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return "", errtext.Errorf("decode %s: %w", KeyText(key), err)
	}
	return version, nil
}

// Put stores v if the object still has the given version, or does not exist if
// version is empty. Otherwise it returns ErrCondition.
func (s *Store) Put(ctx context.Context, key string, v any, version string) error {
	return s.patiently(ctx, key, v, Condition{Absent: version == "", Version: version})
}

// Replace stores v whatever the object holds. It is for objects that only the
// holder of a transaction writes, and for final records, which are the same
// whoever writes them.
func (s *Store) Replace(ctx context.Context, key string, v any) error {
	return s.patiently(ctx, key, v, Condition{Always: true})
}

// patiently sends a write again while the store answers that another write
// is in its way.
func (s *Store) patiently(ctx context.Context, key string, v any, when Condition) error {
	if s.readOnly {
		return coord.ErrReadOnly
	}
	for try := 1; ; try++ {
		err := s.write(ctx, key, v, when)
		switch {
		case errors.Is(err, ErrCondition):
			return errtext.Errorf("%s: %w", KeyText(key), ErrCondition)
		case !errors.Is(err, ErrBusy) || try == maxBusy:
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s *Store) write(ctx context.Context, key string, v any, when Condition) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.backend.Put(ctx, key, body, when)
}

func (s *Store) Registry(ctx context.Context) (Envelope, string, error) {
	var env Envelope
	version, err := s.GetJSON(ctx, "registry.json", &env)
	if s.unwritten && errors.Is(err, ErrMissing) {
		return Envelope{Registry: registry.New()}, "", nil
	}
	if s.readOnly && errors.Is(err, ErrMissing) {
		// It was there when the coordinator was opened.
		return env, "", errDeleted
	}
	if err != nil {
		return env, "", err
	}
	if v := env.Registry.Version; !registry.Supported(v) {
		return env, "", fmt.Errorf("registry format %d is not supported by this tfbraid", v)
	}
	if err := env.Registry.CheckForm(); err != nil {
		return env, "", fmt.Errorf("the registry is damaged: %w", err)
	}
	return env, version, nil
}

func leaseKey(txID string) string  { return "tx/" + txID + "/lease.json" }
func RecordKey(txID string) string { return "tx/" + txID + "/record.json" }
func eventsKey(txID string) string { return "tx/" + txID + "/events/" }

func (s *Store) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	env, version, err := s.Registry(ctx)
	if err != nil {
		return registry.Registry{}, "", err
	}
	reg := env.Registry
	leases := make([]coord.Lease, len(reg.Txs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for i, tx := range reg.Txs {
		if tx.LeaseUntil.IsZero() {
			continue
		}
		g.Go(func() error {
			_, err := s.GetJSON(gctx, leaseKey(tx.ID), &leases[i])
			if errors.Is(err, ErrMissing) {
				return nil // not renewed yet
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return registry.Registry{}, "", err
	}
	for i, l := range leases {
		reg.Txs[i] = l.Renew(reg.Txs[i])
	}
	return reg, coord.Version(version), nil
}

func (s *Store) Swap(ctx context.Context, v coord.Version, next registry.Registry) error {
	if err := next.CheckForm(); err != nil {
		return err
	}
	env, version, err := s.Registry(ctx)
	if err != nil {
		return err
	}
	if version != string(v) {
		return coord.ErrConflict
	}
	// While the registry has a transaction, it is the record of it. Store the
	// final record before the registry forgets the transaction, so that a crash
	// in between loses nothing. It stays correct if the swap fails, because a
	// finished transaction does not change. Two processes that forget the same
	// one at the same time store the same.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	var unnamed atomic.Pointer[error] // why an entry could not be written
	for _, tx := range env.Registry.Txs {
		if _, kept := next.Find(tx.ID); !kept {
			g.Go(func() error {
				if err := s.Replace(gctx, IndexEntry(tx.ID, tx), Indexed{ID: tx.ID}); err != nil {
					unnamed.Store(&err)
				}
				return s.Replace(gctx, RecordKey(tx.ID), tx)
			})
		}
	}
	if err := g.Wait(); err != nil {
		return fmt.Errorf("store final records: %w", err)
	}
	// If each of them has its entry, what was said of the index stays true. If
	// not, nothing is said, as an older version does it: no reservation waits
	// for the index.
	index := env.Index
	if why := unnamed.Load(); why != nil && index != "" {
		index = ""
		s.logf("the index of the history under %s could not be written, so reading the history takes longer: %v", IndexKey, *why)
	}
	return s.replaceRegistry(ctx, env, version, next, index)
}

// replaceRegistry stores next and index in place of env, which was read with
// version. It returns coord.ErrConflict if the registry is no longer that one.
func (s *Store) replaceRegistry(ctx context.Context, env Envelope, version string, next registry.Registry, index string) error {
	id := rand.Text()
	writes := append(env.Writes, id)
	writes = writes[max(0, len(writes)-KeepWrites):]
	err := s.Put(ctx, "registry.json", Envelope{Writes: writes, Index: index, Registry: next}, version)
	if !errors.Is(err, ErrCondition) {
		return err
	}
	// A backend repeats a request whose response was lost. The repetition is
	// refused because of our own first attempt, so look for its ID.
	current, _, err := s.Registry(ctx)
	if err != nil {
		return fmt.Errorf("find out whether the swap succeeded: %w", err)
	}
	if !slices.Contains(current.Writes, id) {
		return coord.ErrConflict
	}
	return nil
}

func (s *Store) Heartbeat(ctx context.Context, txID string, epoch int64, until time.Time) error {
	env, _, err := s.Registry(ctx)
	if err != nil {
		return err
	}
	if tx, ok := env.Registry.Find(txID); !ok || tx.Epoch != epoch || tx.LeaseUntil.IsZero() {
		return coord.ErrStaleEpoch
	}
	for {
		var old coord.Lease
		version, err := s.GetJSON(ctx, leaseKey(txID), &old)
		switch {
		case err != nil && !errors.Is(err, ErrMissing):
			return err
		case old.Epoch > epoch:
			return coord.ErrStaleEpoch
		case old.Epoch == epoch && !until.After(old.Until):
			return nil
		}
		err = s.Put(ctx, leaseKey(txID), coord.Lease{Epoch: epoch, Until: until}, version)
		if !errors.Is(err, ErrCondition) {
			return err
		}
	}
}

func (s *Store) DigestKey(ctx context.Context) ([]byte, error) {
	for {
		var stored struct{ Key []byte }
		_, err := s.GetJSON(ctx, DigestKeyName, &stored)
		if err == nil && len(stored.Key) < 32 {
			err = errors.New("digest-key.json is damaged")
		}
		if !errors.Is(err, ErrMissing) {
			return stored.Key, err
		}
		if s.readOnly && !s.makesKey {
			return nil, fmt.Errorf("create the digest key: %w", coord.ErrReadOnly)
		}
		stored.Key = make([]byte, 32)
		rand.Read(stored.Key)
		// Even a plan, which only reads, tries this one write: without the key
		// the first plans of a new coordinator would have no digest to approve.
		// The key is created once and never changed, so the attempt is harmless.
		err = s.write(ctx, DigestKeyName, stored, Condition{Absent: true})
		switch {
		case errors.Is(err, ErrCondition) || errors.Is(err, ErrBusy):
			continue // another process created it
		case errors.Is(err, ErrDenied) && s.readOnly:
			return nil, fmt.Errorf("create the digest key: %w", coord.ErrReadOnly)
		default:
			return stored.Key, err
		}
	}
}

func EventKey(txID string, n int) string { return fmt.Sprintf("%s%08d.json", eventsKey(txID), n) }

func (s *Store) AppendEvent(ctx context.Context, txID string, e coord.Event) error {
	s.mu.Lock() // keeps the order of events, and one process rarely competes with itself
	defer s.mu.Unlock()
	last, ok := s.journals[txID]
	if !ok {
		if err := s.exists(ctx, txID); err != nil {
			return err
		}
		keys, err := s.list(ctx, eventsKey(txID))
		if err != nil {
			return err
		}
		// The last name that tfbraid gave. An object under another name is
		// no event of a number, and is passed over, as reading does.
		for _, key := range slices.Backward(keys) {
			if n, ok := eventNumber(txID, key); ok {
				last = int(n)
				break
			}
		}
	}
	mine := Entry{Write: rand.Text(), Event: e}
	for n := last + 1; ; n++ {
		err := s.Put(ctx, EventKey(txID, n), mine, "")
		if errors.Is(err, ErrCondition) {
			var found Entry
			_, err = s.GetJSON(ctx, EventKey(txID, n), &found)
			if err == nil && found.Write != mine.Write {
				continue // from another process, or an earlier call that reported an error
			}
		}
		if err != nil {
			return err
		}
		s.journals[txID] = n
		return nil
	}
}

func (s *Store) Transaction(ctx context.Context, txID string) (registry.Tx, error) {
	tx, err := s.transaction(ctx, txID)
	if errors.Is(err, ErrMissing) || err == nil && tx.ID != txID {
		return registry.Tx{}, fmt.Errorf("transaction %s: %w", txID, registry.ErrNotFound)
	}
	return coord.History(tx), err
}

func (s *Store) exists(ctx context.Context, txID string) error {
	_, err := s.transaction(ctx, txID)
	return err
}

// transaction returns a transaction as the registry has it, or, for one that
// the registry has forgotten, its final record. A person may have typed the ID,
// and it becomes a part of a key: what cannot be one is not asked for, as a
// store answers it with an error of its own.
func (s *Store) transaction(ctx context.Context, txID string) (registry.Tx, error) {
	env, _, err := s.Registry(ctx)
	if err != nil {
		return registry.Tx{}, err
	}
	if tx, ok := env.Registry.Find(txID); ok {
		return tx, nil
	}
	if !registry.ValidID(txID) {
		return registry.Tx{}, fmt.Errorf("transaction %q: %w", txID, registry.ErrNotFound)
	}
	var tx registry.Tx
	if _, err := s.GetJSON(ctx, RecordKey(txID), &tx); err != nil {
		return registry.Tx{}, fmt.Errorf("transaction %s: %w", txID, err)
	}
	if err := checkTx(tx); err != nil {
		return registry.Tx{}, fmt.Errorf("%w: transaction %s: %w", coord.ErrDamaged, txID, err)
	}
	return tx, nil
}

// checkTx checks the IDs of a final record.
func checkTx(tx registry.Tx) error { return tx.CheckForm() }

// KeyText is the key of an object in an error: one of another form than those
// that tfbraid makes is for the log.
func KeyText(key string) errtext.Text {
	if ownKey.MatchString(key) {
		return errtext.Own(key)
	}
	return errtext.Name(key)
}

// ownKey is the form of the keys of tfbraid, with IDs as registry.ValidID has them.
var ownKey = regexp.MustCompile(`^(registry|probe|digest-key)\.json$|^(verifications|attempts)/[0-9A-Za-z]{1,40}\.json$|` +
	`^tx/[0-9A-Za-z]{1,40}/(record|lease|writes(-[0-9]{20})?|events/[0-9]{8,10})\.json$`)

// list returns the keys that start with prefix, in order.
func (s *Store) list(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	err := s.backend.List(ctx, prefix, "", func(o Listed) { keys = append(keys, o.Key) })
	if err != nil {
		return nil, err
	}
	slices.Sort(keys) // not every store lists in order
	return keys, nil
}

func (s *Store) Events(ctx context.Context, txID string) ([]coord.Event, error) {
	journal, err := s.Journal(ctx, txID)
	if err != nil || len(journal) == 0 {
		return nil, err
	}
	events := make([]coord.Event, len(journal))
	for i, e := range journal {
		events[i] = e.Event
	}
	return events, nil
}

// Journal gives each event the number in the name of its object. An object
// under another name is read like the others, as Events always did, and has
// the number 0: tfbraid wrote no such name. Those come first. A mark of
// recover counts events from the start of the journal (13.7), so an event that
// is appended later must go behind every event that was counted: after a name
// that sorts last it would not.
func (s *Store) Journal(ctx context.Context, txID string) ([]coord.Numbered, error) {
	if !registry.ValidID(txID) {
		return nil, nil // nothing was recorded for what is no ID
	}
	keys, err := s.list(ctx, eventsKey(txID))
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	slices.SortStableFunc(keys, func(a, b string) int {
		_, ours := eventNumber(txID, a)
		_, theirs := eventNumber(txID, b)
		switch {
		case ours == theirs:
			return 0
		case ours:
			return 1
		}
		return -1
	})
	events := make([]coord.Numbered, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for i, key := range keys {
		g.Go(func() error {
			body, _, err := s.get(gctx, key)
			if err != nil {
				return err
			}
			var e Entry
			if err := json.Unmarshal(body, &e); err != nil {
				return errtext.Errorf("%w: decode %s: %w", coord.ErrDamaged, KeyText(key), err)
			}
			events[i].Event = e.Event
			if n, ok := eventNumber(txID, key); ok {
				events[i].N = n
			}
			return nil
		})
	}
	return events, g.Wait()
}

// eventNumber returns the number of the event that the object key holds, if
// the key is one that EventKey gives.
func eventNumber(txID, key string) (int64, bool) {
	digits := strings.TrimSuffix(strings.TrimPrefix(key, eventsKey(txID)), ".json")
	n, err := strconv.ParseInt(digits, 10, 32)
	return n, err == nil && n > 0 && key == EventKey(txID, int(n))
}

// Written is the content of an object with writes.
type Written struct {
	Writes []coord.Write `json:"writes"`
}

// The writes of a transaction have one object for each epoch that recorded
// any. Twenty digits hold every epoch, so the keys sort like the epochs.
func writesPrefix(txID string) string { return "tx/" + txID + "/writes" }
func WritesKey(txID string, epoch int64) string {
	return fmt.Sprintf("%s-%020d.json", writesPrefix(txID), epoch)
}

// writesEpoch returns the epoch that an object with writes belongs to. The
// name without an epoch is the one that older versions of tfbraid wrote: it
// counts as older than every epoch.
func writesEpoch(txID, key string) (epoch int64, ok bool) {
	if key == writesPrefix(txID)+".json" {
		return 0, true
	}
	digits := strings.TrimSuffix(strings.TrimPrefix(key, writesPrefix(txID)+"-"), ".json")
	epoch, err := strconv.ParseInt(digits, 10, 64)
	return epoch, err == nil && epoch > 0 && key == WritesKey(txID, epoch)
}

func (s *Store) RecordWrites(ctx context.Context, txID string, epoch int64, writes []coord.Write) error {
	if s.readOnly {
		return coord.ErrReadOnly
	}
	if err := coord.CheckWrites(writes); err != nil {
		return fmt.Errorf("record the writes of transaction %s: %w", txID, err)
	}
	tx, err := s.transaction(ctx, txID)
	if err != nil {
		return err
	}
	if tx.Epoch != epoch {
		return fmt.Errorf("record the writes of transaction %s, which has epoch %d, at epoch %d: %w", txID, tx.Epoch, epoch, coord.ErrStaleEpoch)
	}
	// The transaction can be taken over between that look and this write, and
	// no condition on this object could tell. So every epoch writes an object
	// of its own: a holder that lost the transaction can at worst replace the
	// list of its own epoch, which Writes passes over once a later one exists.
	// Within an epoch only its holder writes, and it writes the whole list, so
	// a repetition after a lost response stores the same again.
	return s.Replace(ctx, WritesKey(txID, epoch), Written{writes})
}

func (s *Store) Writes(ctx context.Context, txID string) ([]coord.Write, error) {
	tx, err := s.transaction(ctx, txID)
	if errors.Is(err, ErrMissing) || errors.Is(err, registry.ErrNotFound) {
		return nil, nil // not known, or no ID at all: nothing was recorded
	}
	if err != nil {
		return nil, err
	}
	keys, err := s.list(ctx, writesPrefix(txID))
	if err != nil {
		return nil, err
	}
	// The list of the latest epoch that recorded one. The registry says how far
	// the transaction got: an object beyond that is not of this transaction.
	newest, at := "", int64(-1)
	for _, key := range keys {
		if epoch, ok := writesEpoch(txID, key); ok && epoch > at && epoch <= tx.Epoch {
			newest, at = key, epoch
		}
	}
	if newest == "" {
		return nil, nil
	}
	var w Written
	if _, err := s.GetJSON(ctx, newest, &w); err != nil {
		return nil, err
	}
	slices.SortFunc(w.Writes, func(a, b coord.Write) int { return strings.Compare(a.Address, b.Address) })
	return w.Writes, nil
}

const verificationsKey = "verifications/"

func (s *Store) RecordVerification(ctx context.Context, v coord.Verification) error {
	if s.readOnly {
		return coord.ErrReadOnly
	}
	if err := v.Check(); err != nil {
		return err
	}
	// Twenty digits hold every position, so the keys sort like the positions.
	key := fmt.Sprintf("%s%020d.json", verificationsKey, v.Seq)
	v.At = v.At.UTC()
	err := s.Put(ctx, key, v, "")
	if !errors.Is(err, ErrCondition) {
		return err
	}
	// It is there: from our own first attempt, whose response was lost, or
	// from someone else.
	var old coord.Verification
	if _, err := s.GetJSON(ctx, key, &old); err != nil {
		return err
	}
	if !old.Same(v) {
		return fmt.Errorf("position %d has another verification already", v.Seq)
	}
	return nil
}

func (s *Store) Verifications(ctx context.Context) ([]coord.Verification, error) {
	keys, err := s.list(ctx, verificationsKey)
	if err != nil {
		return nil, err
	}
	out, err := readAll(ctx, s, keys, func(v coord.Verification) error { return registry.CheckIDs(v.Transactions...) })
	slices.SortFunc(out, func(a, b coord.Verification) int { return cmp.Compare(a.Seq, b.Seq) })
	return out, err
}

const attemptsKey = "attempts/"

func (s *Store) RecordAttempt(ctx context.Context, a coord.Attempt) error {
	if s.readOnly {
		return coord.ErrReadOnly
	}
	if err := a.Check(); err != nil {
		return err
	}
	key := attemptsKey + a.ID + ".json"
	a.BeganAt, a.EndedAt = a.BeganAt.UTC(), a.EndedAt.UTC()
	err := s.Put(ctx, key, a, "")
	if !errors.Is(err, ErrCondition) {
		return err
	}
	// It is there: from our own first attempt at the write, whose response was
	// lost, or from an earlier call.
	var old coord.Attempt
	if _, err := s.GetJSON(ctx, key, &old); err != nil {
		return err
	}
	if !old.Same(a) {
		return fmt.Errorf("the ID %s has another attempt already", a.ID)
	}
	return nil
}

func (s *Store) Attempts(ctx context.Context, since time.Time) ([]coord.Attempt, error) {
	// The IDs sort by time, so what is older is not even listed. A store that
	// ignores where to start costs time and changes nothing.
	from := attemptsKey + coord.IDTime(since)
	var keys []string
	err := s.backend.List(ctx, attemptsKey, from, func(o Listed) {
		if o.Key > from {
			keys = append(keys, o.Key)
		}
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(keys)
	return readAll(ctx, s, keys, func(a coord.Attempt) error { return registry.CheckIDs(a.ID, a.TxID) })
}

// readAll returns the content of the objects, in the order of the keys. An
// object that does not decode, or that check refuses, is left out, and the error, which is
// coord.ErrDamaged then, comes with the others. One that is gone since it was
// listed is left out without a word.
func readAll[T any](ctx context.Context, s *Store, keys []string, check func(T) error) ([]T, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	read, broken := make([]*T, len(keys)), make([]error, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for i, key := range keys {
		g.Go(func() error {
			body, _, err := s.get(gctx, key)
			if errors.Is(err, ErrMissing) {
				return nil
			}
			if err != nil {
				return err
			}
			value := new(T)
			err = json.Unmarshal(body, value)
			if err == nil {
				err = check(*value)
			}
			if err != nil {
				broken[i] = errtext.Errorf("decode %s: %w", KeyText(key), err)
				return nil
			}
			read[i] = value
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	var out []T
	for _, value := range read {
		if value != nil {
			out = append(out, *value)
		}
	}
	if err := errors.Join(broken...); err != nil {
		return out, fmt.Errorf("%w: %w", coord.ErrDamaged, err)
	}
	return out, nil
}

// The index of the final records (DESIGN.md 13.6). tx/ holds the objects of
// every event beside the records, so finding the records there costs a listing
// of all that was ever written. records/ has one small object for each record,
// and its name begins with the time at which the transaction changed last, so
// a listing can start at the time that is asked for. The record itself stays
// where it was: an entry only says that there is one.
const (
	IndexKey = "records/"
	// StampLayout makes the keys sort like the times: UTC, a fixed width.
	StampLayout = "20060102T150405.000000000Z"
	// StampAlways is after every time that is asked for.
	StampAlways = "99991231T235959.999999999Z"
)

// Indexed is the content of an entry. Nothing reads it: the key says it all.
type Indexed struct {
	ID string `json:"id"`
}

// stamp returns a time as it stands in a key, if it can stand there.
func stamp(t time.Time) (string, bool) {
	t = t.UTC()
	if t.Year() < 0 || t.Year() > 9999 {
		return "", false
	}
	return t.Format(StampLayout), true
}

// IndexEntry returns the key of the entry for the record of the transaction
// id, which holds tx. The time in it is never before the UpdatedAt of the
// record: a transaction that has ended no longer changes it, and one that has
// not is found whatever time is asked for.
func IndexEntry(id string, tx registry.Tx) string {
	if tx.Status.Holds() {
		return IndexKey + StampAlways + "-" + id + ".json"
	}
	return EntryAt(id, tx.UpdatedAt)
}

func EntryAt(id string, t time.Time) string {
	at, ok := stamp(t)
	if !ok {
		at = StampAlways
	}
	return IndexKey + at + "-" + id + ".json"
}

// IndexedID returns the ID of the transaction that an entry is for.
func IndexedID(key string) (id string, ok bool) {
	rest, ok := strings.CutPrefix(key, IndexKey)
	id, json := strings.CutSuffix(rest, ".json")
	if !ok || !json || len(id) <= len(StampLayout)+1 || id[len(StampLayout)] != '-' {
		return "", false
	}
	id = id[len(StampLayout)+1:]
	return id, !strings.Contains(id, "/")
}

// MaxSkew is how far the clocks of the store and of the processes that write
// to it are trusted to be together, where that only saves reading objects.
const MaxSkew = 24 * time.Hour

// Transactions reads the registry, and the final record of each transaction
// that it has forgotten. The registry comes first: what is forgotten after
// that is in what was read, and has its record before it is forgotten.
func (s *Store) Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error) {
	env, version, err := s.Registry(ctx)
	if err != nil {
		return nil, err
	}
	found := env.Registry.Txs
	var damaged error
	// Every transaction that ended released its footprint at a position of the
	// log, so a floor of 0 says that none was forgotten.
	if env.Registry.Floor > 0 {
		var records []registry.Tx
		indexed := env.Index == IndexComplete
		if indexed {
			records, err = s.fromIndex(ctx, env.Registry, since)
			if errors.Is(err, ErrDenied) && !errors.Is(err, coord.ErrDamaged) {
				s.logf("the index of the history may not be read, so this takes longer: %v", err)
				indexed = false
			}
		}
		if !indexed {
			records, err = s.fromEverything(ctx, env, version, since)
		}
		if errors.Is(err, coord.ErrDamaged) {
			damaged = err
		} else if err != nil {
			return nil, err
		}
		found = slices.Concat(found, records)
	}
	var out []registry.Tx
	for _, tx := range found {
		if !tx.UpdatedAt.Before(since) {
			out = append(out, coord.History(tx))
		}
	}
	slices.SortFunc(out, func(a, b registry.Tx) int { return cmp.Compare(a.ID, b.ID) })
	return out, damaged
}

// fromIndex reads the records that the index names from since on, for the
// transactions that reg does not have. The index must be complete.
func (s *Store) fromIndex(ctx context.Context, reg registry.Registry, since time.Time) ([]registry.Tx, error) {
	// A store that ignores where to start costs time and changes nothing, and
	// so does a time that cannot stand in a key.
	from := ""
	if at, ok := stamp(since); ok {
		from = IndexKey + at
	}
	seen := map[string]bool{}
	var keys []string
	err := s.backend.List(ctx, IndexKey, from, func(o Listed) {
		id, ok := IndexedID(o.Key)
		if _, known := reg.Find(id); !ok || known || seen[id] || o.Key <= from {
			return // the registry is the record as long as it has it
		}
		seen[id] = true
		keys = append(keys, RecordKey(id))
	})
	if err != nil {
		return nil, err
	}
	// An entry is written before its record, and outlives it where a rule of
	// the bucket deletes old objects. readAll passes over what is not there.
	return readAll(ctx, s, keys, checkTx)
}

// fromEverything finds the records without the index, by listing tx/ as a
// whole, as every tfbraid before the index did: a transaction that ended
// lately can have begun, and have its ID, at any time before. A process that
// may write completes the index on the way, so that the next one need not do
// this again.
func (s *Store) fromEverything(ctx context.Context, env Envelope, version string, since time.Time) ([]registry.Tx, error) {
	token := ""
	if !s.readOnly && env.Index != IndexComplete {
		token = s.beginIndex(ctx, env, version)
	}
	var all []record
	var wanted []string
	err := s.backend.List(ctx, "tx/", "", func(o Listed) {
		id, ok := strings.CutSuffix(strings.TrimPrefix(o.Key, "tx/"), "/record.json")
		if !ok {
			return
		}
		all = append(all, record{id, o.Modified})
		if _, known := env.Registry.Find(id); known {
			return // the registry is the record as long as it has it
		}
		// The record is written after the transaction has ended.
		if o.Modified != nil && o.Modified.Before(since.Add(-MaxSkew)) {
			return
		}
		wanted = append(wanted, o.Key)
	})
	if err != nil {
		return nil, err
	}
	if token != "" {
		// The answer does not depend on the index. If this fails, the next
		// process that reads the history tries again.
		if err := s.completeIndex(ctx, token, all); err != nil {
			s.logf("the index of the history under %s is not complete, so reading the history takes longer: %v", IndexKey, err)
		}
	}
	return readAll(ctx, s, wanted, checkTx)
}

// record is a final record that a listing has shown.
type record struct {
	id       string
	modified *time.Time
}

// sameWrite is how much later than its entry a record can be written for the
// two to be of one swap, its repeats included. A transaction is forgotten a day
// after it ended at the earliest, so a second time is always later than that.
const sameWrite = time.Hour

// casTries is how often a change of Index is attempted while others swap.
const casTries = 5

// manyRecords is from how many on it is worth a line that the index is made:
// each costs a read and a write, about 3 ms in all where one takes 20.
const manyRecords = 500

// setIndex changes Index from one value to another, and nothing else. It
// reports whether it did; it did not if Index was no longer the first value.
func (s *Store) setIndex(ctx context.Context, env Envelope, version string, from, to string) (bool, error) {
	for try := 1; ; try++ {
		if env.Index != from {
			return false, nil
		}
		err := s.replaceRegistry(ctx, env, version, env.Registry, to)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, coord.ErrConflict) || try == casTries {
			return false, err
		}
		if env, version, err = s.Registry(ctx); err != nil {
			return false, err
		}
	}
}

// beginIndex returns the token under which this process may complete the
// index, or nothing if it may not now. The token is in the registry before
// this returns, and stays there as long as every swap is one of a tfbraid
// that writes an entry for each transaction that it forgets. So whoever lists
// the records after this, and finds the token still there afterwards, has
// seen every record that has no entry.
func (s *Store) beginIndex(ctx context.Context, env Envelope, version string) string {
	if env.Index != "" {
		return env.Index // another process began; its token says the same for us
	}
	token := rand.Text()
	if ok, err := s.setIndex(ctx, env, version, "", token); err != nil {
		s.logf("the index of the history under %s could not be begun, so reading the history takes longer: %v", IndexKey, err)
		return ""
	} else if !ok {
		return "" // another process began just now
	}
	return token
}

// completeIndex writes the entries that are missing for records, which are all
// that there are, and then says in the registry that the index is complete, if
// the token is still there.
func (s *Store) completeIndex(ctx context.Context, token string, records []record) error {
	has := map[string]time.Time{}
	err := s.backend.List(ctx, IndexKey, "", func(o Listed) {
		if id, ok := IndexedID(o.Key); ok {
			if at := orZero(o.Modified); !has[id].After(at) {
				has[id] = at
			}
		}
	})
	if err != nil {
		return err
	}
	// An entry is written just before its record. One that is older is of a
	// transaction that was forgotten, came back with an old registry.json, and
	// changed again: it has another time now. Both times are of the store.
	records = slices.DeleteFunc(records, func(r record) bool {
		at, ok := has[r.id]
		return ok && !at.Before(orZero(r.modified).Add(-sameWrite))
	})
	if len(records) >= manyRecords {
		s.logf("making the index of the history, once, for %d transactions", len(records))
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for _, r := range records {
		id := r.id
		g.Go(func() error {
			// The time of the entry comes from the record itself, not from a
			// clock of the store.
			body, _, err := s.get(gctx, RecordKey(id))
			if errors.Is(err, ErrMissing) {
				return nil // deleted since it was listed
			}
			if err != nil {
				return err
			}
			var tx registry.Tx
			var key string
			switch damaged := json.Unmarshal(body, &tx) != nil || checkTx(tx) != nil; {
			case !damaged:
				key = IndexEntry(id, tx)
			case r.modified != nil:
				// It is reported for the times for which it is read without
				// the index (fromEverything), and no others: an old one must
				// not get into the way of every command.
				key = EntryAt(id, r.modified.Add(MaxSkew))
			default:
				key = IndexKey + StampAlways + "-" + id + ".json"
			}
			return s.Replace(gctx, key, Indexed{ID: id})
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	env, version, err := s.Registry(ctx)
	if err != nil {
		return err
	}
	_, err = s.setIndex(ctx, env, version, token, IndexComplete)
	return err
}

func orZero(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
